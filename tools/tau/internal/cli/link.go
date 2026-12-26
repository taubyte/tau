package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/core/service"
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/public"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/tools/tau/internal/api"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

// link.go is `tau link` and `tau unlink`: a repository joins or leaves a project,
// one at a time, the main repository first and last. Everything at the git
// host is done with this profile's own credential, never the cloud's. Linking
// generates a webhook secret and an ed25519 deploy key, installs the hook (to
// https://forge.<fqdn>/hook/<id>) and the read-only key, and hands auth their secret
// halves. Unlinking has auth drop the link and its credentials, then removes
// the hook and the key, found by their names, which carry the cloud and the project.
// Linking a repository linked already relinks it: the cloud's earlier hook
// and key there go at once when the link is pending, and once the cloud proves the
// new ones when it is proven, since until then they are what serves; --wait bounds
// how long link waits for that.
// --create creates a repository that does not exist yet; --push pushes the
// directory to the main repository last, so that push is its first build;
// --manual installs nothing and prints what to install.

func linkCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "link [repository...]",
		Short: "link repositories to the project, the main one first, installing their webhooks and deploy keys",
		Long: "The project is the directory's (`tau project create`) or --project. A project's first repository is\n" +
			"its main one. The webhooks and read-only deploy keys are installed by this CLI with your forge\n" +
			"credential (`tau forge connect <host>`), which needs admin on each repository; --manual prints them\n" +
			"instead. With no repository named, the directory's git origin is linked.",
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := flagString(cmd, "dir")
			keyer, err := keysFor(env)
			if err != nil {
				return err
			}
			repos := args
			if len(repos) == 0 {
				origin := originOf(cmd.Context(), dir)
				if origin == "" {
					if !prompting(cmd, env) {
						return errors.New("name a repository to link: tau link <repository>")
					}
					if origin, err = env.Prompter.Input("Repository", "", func(s string) error { _, err := repoKey(keyer, s); return err }); err != nil {
						return err
					}
				}
				repos = []string{origin}
			}
			keys := make([]repokey.Key, 0, len(repos))
			for _, r := range repos {
				k, err := repoKey(keyer, r)
				if err != nil {
					return err
				}
				keys = append(keys, k)
			}
			manual := flagBool(cmd, "manual")
			if manual && (flagBool(cmd, "create") || flagBool(cmd, "push")) {
				return errors.New("--manual touches no forge, so it cannot --create or --push")
			}

			cfg, name, _, cl, err := current(cmd, env)
			if err != nil {
				return err
			}
			bound, err := boundProject(cmd, cl)
			if err != nil {
				return err
			}
			callback, err := hookURL(cmd, cl, bound.ProjectID)
			if err != nil {
				return err
			}
			forges, err := forgesFor(env, callback)
			if err != nil {
				return err
			}
			at := &forgeWork{forges: forges, creds: forgeCreds{env: env, cfg: cfg, name: name, cl: cl, now: time.Now}, sessions: map[string]*forge.Session{}}
			title := deployKeyTitle(callback, bound.ProjectID)

			t := theme(env)
			var b strings.Builder
			out := linkOutput{Link: *bound}
			var (
				main    repoState
				pending bool
				waits   []relinking
			)
			for _, k := range keys {
				st := repoState{key: k}
				if !manual {
					if st, err = at.inspect(cmd.Context(), k, flagBool(cmd, "create"), !flagBool(cmd, "public")); err != nil {
						return err
					}
				}
				c, err := newRepoCreds(st.key, title)
				if err != nil {
					return err
				}
				var paste []manualInstall
				if manual {
					if paste, err = manualFor(forges, []repoCreds{c}, callback); err != nil {
						return err
					}
				}
				// AUTH FIRST: a caller it refuses has nothing installed at the forge.
				linked, err := cl.Orgs().LinkRepository(cmd.Context(), connect.NewRequest(&authv1.LinkRepositoryRequest{
					Project: bound.ProjectID, Repository: st.key.String(), HookSecret: c.hook.Expose(), DeployKey: c.private,
				}))
				if err != nil {
					return fmt.Errorf("linking %s: %w", st.key, err)
				}
				// A RELINK OF A PROVEN LINK: the earlier webhook and deploy key
				// serve until the cloud proves these, so they stay until then.
				relink := linked.Msg.GetRelink()
				c.relink = relink != ""
				role := "linked"
				if linked.Msg.GetMain() {
					role, main = "linked as the main repository", st
				}
				if c.relink {
					role = "relinked"
				} else {
					pending = true
				}
				b.WriteString(t.Done(fmt.Sprintf("%s %s", role, st.key)))
				if st.created {
					b.WriteString(t.Muted.Render("  created "+st.key.String()) + "\n")
				}
				if manual {
					out.Install = append(out.Install, paste...)
					if c.relink {
						b.WriteString(t.Muted.Render("  the earlier webhook and deploy key serve until the cloud proves these; delete them once it has") + "\n")
					}
					continue
				}
				earlier, err := at.install(cmd.Context(), c, callback)
				if err != nil {
					return fmt.Errorf("installing the webhook and deploy key on %s: %w", st.key, err)
				}
				switch {
				case c.relink:
					waits = append(waits, relinking{key: st.key, credentials: relink, earlier: earlier})
				case !earlier.none():
					b.WriteString(t.Muted.Render("  deleted this cloud's earlier webhook and deploy key on "+st.key.String()) + "\n")
				}
				b.WriteString(t.Muted.Render("  installed a webhook and a read-only deploy key on "+st.key.String()) + "\n")
			}
			if manual {
				b.WriteString("\nInstall these yourself; nothing was sent to the forge.\n")
				for _, m := range out.Install {
					fmt.Fprintf(&b, "\n%s\n  webhook      %s (push events, application/json)\n  secret       %s\n  deploy key   %s (read-only)\n",
						t.Accent.Render(m.Repository), m.Webhook, m.Secret, m.DeployKey)
				}
			}
			if pending {
				b.WriteString(t.Muted.Render("  pending until the cloud proves the link") + "\n")
			}

			if out.Repositories, err = linkedTo(cmd.Context(), cl, bound.ProjectID); err != nil {
				return err
			}
			if err := config.WriteLink(dir, out.Link); err != nil {
				return err
			}
			if flagBool(cmd, "push") {
				if main.key.Host == "" {
					return errors.New("--push pushes to the main repository, and none was linked here")
				}
				commit, err := at.push(cmd.Context(), dir, main)
				if err != nil {
					return fmt.Errorf("pushing %s: %w", main.key, err)
				}
				out.Pushed = commit
				b.WriteString(t.Muted.Render("  pushed "+commit+" to "+main.key.String()) + "\n")
			}
			if len(waits) > 0 {
				done, err := at.settle(cmd.Context(), cl.Orgs(), bound.ProjectID, waits, flagDuration(cmd, "wait"))
				for _, k := range done.proven {
					b.WriteString(t.Muted.Render("  the cloud proved the new webhook and deploy key; deleted this cloud's earlier ones on "+k.String()) + "\n")
				}
				for _, k := range done.waiting {
					out.Relinking = append(out.Relinking, k.String())
					b.WriteString(t.Muted.Render("  the cloud has not proved the new webhook and deploy key on "+k.String()+" yet: the earlier ones serve until it does, and stay installed until it is linked again") + "\n")
				}
				for _, k := range done.replaced {
					b.WriteString(t.Muted.Render("  "+k.String()+" was relinked again or unlinked meanwhile: its webhooks and deploy keys were left as they are") + "\n")
				}
				if err != nil {
					return err
				}
			}
			return emit(cmd, env, out, b.String())
		},
	}
	addDir(cmd)
	addProject(cmd)
	cmd.Flags().Bool("create", false, "create the repositories that do not exist yet, in the namespace each one names")
	cmd.Flags().Bool("public", false, "with --create, make the new repositories public (default private)")
	cmd.Flags().Bool("push", false, "push this directory to the main repository once it is linked")
	cmd.Flags().String("callback", "", "the webhook URL to install (default https://forge.<cloud fqdn>/hook/<id>)")
	cmd.Flags().Bool("manual", false, "install nothing on the forge: print the webhooks and deploy keys to add by hand")
	cmd.Flags().Duration("wait", time.Minute, "how long a relink waits for the cloud to prove the new webhook and deploy key before leaving the earlier ones installed")
	return cmd
}

func unlinkCommand(env Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "unlink <repository>",
		Short: "unlink a repository from the project and remove its webhook and deploy key",
		Long: "The main repository is unlinked last. auth drops the link and its credentials; this CLI then\n" +
			"removes the webhook and deploy key it installed, with your forge credential. --manual removes\n" +
			"nothing at the forge.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			keyer, err := keysFor(env)
			if err != nil {
				return err
			}
			k, err := repoKey(keyer, args[0])
			if err != nil {
				return err
			}
			cfg, name, _, cl, err := current(cmd, env)
			if err != nil {
				return err
			}
			bound, err := boundProject(cmd, cl)
			if err != nil {
				return err
			}
			callback, err := hookURL(cmd, cl, bound.ProjectID)
			if err != nil {
				return err
			}
			if _, err := cl.Orgs().UnlinkRepository(cmd.Context(), connect.NewRequest(&authv1.UnlinkRepositoryRequest{Project: bound.ProjectID, Repository: k.String()})); err != nil {
				return fmt.Errorf("unlinking %s: %w", k, err)
			}
			t := theme(env)
			text := t.Done("unlinked " + k.String())
			if !flagBool(cmd, "manual") {
				forges, err := forgesFor(env, callback)
				if err != nil {
					return err
				}
				at := &forgeWork{forges: forges, creds: forgeCreds{env: env, cfg: cfg, name: name, cl: cl, now: time.Now}, sessions: map[string]*forge.Session{}}
				if err := at.uninstall(cmd.Context(), k, callback, deployKeyTitle(callback, bound.ProjectID)); err != nil {
					return fmt.Errorf("removing the webhook and deploy key from %s: %w", k, err)
				}
				text += t.Muted.Render("  removed its webhook and deploy key") + "\n"
			}
			out := linkOutput{Link: *bound}
			if out.Repositories, err = linkedTo(cmd.Context(), cl, bound.ProjectID); err != nil {
				return err
			}
			if err := config.WriteLink(flagString(cmd, "dir"), out.Link); err != nil {
				return err
			}
			return emit(cmd, env, out, text)
		},
	}
	addDir(cmd)
	addProject(cmd)
	cmd.Flags().String("callback", "", "the webhook URL that was installed (default https://forge.<cloud fqdn>/hook/<id>)")
	cmd.Flags().Bool("manual", false, "remove nothing at the forge")
	return cmd
}

// boundProject is the project a command acts on, as auth knows it: --project, or
// the directory's.
func boundProject(cmd *cobra.Command, cl *api.Client) (*config.Link, error) {
	id := flagString(cmd, "project")
	l, err := config.ReadLink(flagString(cmd, "dir"))
	switch {
	case id != "" && (err != nil || l.ProjectID != id):
		l = &config.Link{ProjectID: id, Profile: flagString(cmd, "profile")}
	case err != nil:
		return nil, err
	}
	p, err := cl.Orgs().GetProject(cmd.Context(), connect.NewRequest(&authv1.OrgProjectRequest{Id: l.ProjectID}))
	if err != nil {
		return nil, fmt.Errorf("project %s: %w", l.ProjectID, err)
	}
	l.Name = projectOut(p.Msg).path()
	return l, nil
}

// linkedTo is a project's repositories, the main one first.
func linkedTo(ctx context.Context, cl *api.Client, project string) ([]string, error) {
	resp, err := cl.Orgs().ListLinks(ctx, connect.NewRequest(&authv1.ListLinksRequest{Project: project}))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range resp.Msg.GetLinks() {
		out = append(out, l.GetRepository())
	}
	return out, nil
}

// hookURL is where a git host delivers id's pushes: --callback, or the cloud's
// forge service under the name the cloud reports.
func hookURL(cmd *cobra.Command, cl *api.Client, id string) (*url.URL, error) {
	base := flagString(cmd, "callback")
	if base == "" {
		fqdn, err := cl.Fqdn(cmd.Context())
		if err != nil {
			return nil, fmt.Errorf("asking the cloud its name: %w (or pass --callback)", err)
		}
		return url.Parse("https://" + service.Forge + "." + fqdn + "/hook/" + url.PathEscape(id))
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("--callback %q is not an http(s) URL", base)
	}
	return u, nil
}

// forgesFor is the injected registry, or the public forges. A plain-http
// callback — a development cloud — is allowed only when asked for by name.
func forgesFor(env Env, callback *url.URL) (*forge.Registry, error) {
	if env.Forges != nil {
		return env.Forges, nil
	}
	return public.Registry(forge.Policy{AllowInsecureCallback: callback.Scheme == "http"})
}

// linkOutput is what link and unlink print under -o json. Relinking is each
// repository whose relink the cloud had not proven when the wait ran out, its
// earlier webhook and deploy key left installed.
type linkOutput struct {
	config.Link
	Pushed    string          `json:"pushed,omitempty"`
	Install   []manualInstall `json:"install,omitempty"`
	Relinking []string        `json:"relinking,omitempty"`
}

// manualInstall is what one repository needs installed by hand.
type manualInstall struct {
	Repository string `json:"repository"`
	Webhook    string `json:"webhook"`
	Secret     string `json:"secret"`
	DeployKey  string `json:"deploy_key"`
}

// repoCreds are one repository's webhook secret and deploy key.
type repoCreds struct {
	repository     repokey.Key
	hook           forge.Secret
	title          string
	private, authz string
	// relink is whether they relink a link the cloud has proven, whose earlier
	// webhook and deploy key serve until the cloud proves these.
	relink bool
}

func newRepoCreds(k repokey.Key, title string) (repoCreds, error) {
	secret, err := forge.NewSecret()
	if err != nil {
		return repoCreds{}, err
	}
	private, authz, err := newDeployKey(title + " " + k.String())
	if err != nil {
		return repoCreds{}, err
	}
	return repoCreds{repository: k, hook: secret, title: title, private: private, authz: authz}, nil
}

// deployKeyTitle names this cloud's deploy keys for one project, so a link finds
// its own and two projects sharing a repository never touch each other's.
func deployKeyTitle(callback *url.URL, project string) string {
	return "tau " + callback.Host + " " + project
}

// newDeployKey is an ed25519 key pair: the private half in OpenSSH PEM, the
// public half as an authorized_keys line.
func newDeployKey(comment string) (private, authz string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), nil
}

// manualFor is what would have been installed on each forge. The secret is the
// WIRE form the forge's signing scheme derives, which is what a forge is
// given and signs with.
func manualFor(forges *forge.Registry, creds []repoCreds, callback *url.URL) ([]manualInstall, error) {
	out := make([]manualInstall, 0, len(creds))
	for _, c := range creds {
		d, err := forges.Driver(c.repository.Host)
		if err != nil {
			return nil, err
		}
		sig, ok := d.(forge.Signatures)
		if !ok {
			return nil, fmt.Errorf("%s: this forge's deliveries cannot be verified", c.repository.Host)
		}
		wire, err := sig.Scheme().Wire(c.hook)
		if err != nil {
			return nil, err
		}
		out = append(out, manualInstall{Repository: c.repository.String(), Webhook: callback.String(), Secret: wire, DeployKey: c.authz})
	}
	return out, nil
}
