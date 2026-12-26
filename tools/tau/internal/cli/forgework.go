package cli

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"

	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
)

// forgeWork is what `tau link` and `tau unlink` do at the forges, one session per host under
// the profile's own credential for it.
type forgeWork struct {
	forges   *forge.Registry
	creds    forgeCreds
	sessions map[string]*forge.Session
	tokens   map[string]forge.Credential
}

// repoState is a repository as the forge answered for it.
type repoState struct {
	key           repokey.Key
	defaultBranch string
	created       bool
}

func (w *forgeWork) session(ctx context.Context, host string) (*forge.Session, error) {
	if s, ok := w.sessions[host]; ok {
		return s, nil
	}
	cred, err := w.creds.credential(ctx, host)
	if err != nil {
		return nil, err
	}
	s, err := w.forges.Host(host, cred)
	if err != nil {
		return nil, err
	}
	if w.tokens == nil {
		w.tokens = map[string]forge.Credential{}
	}
	w.sessions[host], w.tokens[host] = s, cred
	return s, nil
}

// inspect reads k at its forge — creating it first when asked and it is not
// there — and checks the credential may install on it.
func (w *forgeWork) inspect(ctx context.Context, k repokey.Key, create, private bool) (repoState, error) {
	s, err := w.session(ctx, k.Host)
	if err != nil {
		return repoState{}, err
	}
	var st repoState
	repo, err := s.Repository(ctx, k)
	var missing *forge.NotFoundError
	switch {
	case errors.As(err, &missing) && create:
		if repo, err = s.Create(ctx, k, forge.CreateOptions{Private: private}); err != nil {
			return repoState{}, fmt.Errorf("creating %s: %w", k, err)
		}
		st.created = true
	case err != nil:
		return repoState{}, fmt.Errorf("reading %s on its forge: %w", k, err)
	}
	// THE FORGE'S SPELLING, because a delivery names the repository the way
	// the forge does and the cloud compares it exactly.
	st.key, st.defaultBranch = repo.Key, repo.DefaultBranch

	// ASKED BEFORE ANYTHING IS REGISTERED: installing a webhook and a deploy
	// key takes admin on most forges, and a link that registered the id and
	// then could not install would leave a project nobody can push to.
	access, err := s.Access(ctx, st.key)
	if err != nil {
		return repoState{}, fmt.Errorf("reading your access to %s: %w", st.key, err)
	}
	if !access.CanAdmin() {
		return repoState{}, fmt.Errorf("your %s credential may not administer %s, and installing a webhook and a deploy key takes admin (or run with --manual)", k.Host, st.key)
	}
	return st, nil
}

// ours is this cloud's webhooks and deploy keys for a project on a repository,
// found by their names, which is how tau finds its own and lets no duplicate pile
// up: the hook's callback, and the key's title.
type ours struct {
	hooks, keys []forge.Handle
}

func (o ours) none() bool { return len(o.hooks) == 0 && len(o.keys) == 0 }

// oursOn is what of this cloud's there is on k for callback and title.
func oursOn(ctx context.Context, s *forge.Session, k repokey.Key, callback *url.URL, title string) (ours, error) {
	var o ours
	hooks, err := s.ListPushHooks(ctx, k)
	if err != nil {
		return ours{}, fmt.Errorf("listing %s's webhooks: %w", k, err)
	}
	for _, h := range hooks {
		if h.Callback == callback.String() {
			o.hooks = append(o.hooks, h.Handle)
		}
	}
	keys, err := s.ListDeployKeys(ctx, k)
	if err != nil {
		return ours{}, fmt.Errorf("listing %s's deploy keys: %w", k, err)
	}
	for _, dk := range keys {
		if dk.Title == title {
			o.keys = append(o.keys, dk.Handle)
		}
	}
	return o, nil
}

// remove deletes them from k.
func (o ours) remove(ctx context.Context, s *forge.Session, k repokey.Key) error {
	for _, h := range o.hooks {
		if err := s.RemovePushHook(ctx, k, h); err != nil {
			return err
		}
	}
	for _, dk := range o.keys {
		if err := s.RemoveDeployKey(ctx, k, dk); err != nil {
			return err
		}
	}
	return nil
}

// install puts c's webhook and read-only deploy key on its repository, and is this
// cloud's earlier ones there. Those go first, unless c relinks a link the cloud has
// proven: they serve until it proves c's, so they stay, for settle to delete.
func (w *forgeWork) install(ctx context.Context, c repoCreds, callback *url.URL) (ours, error) {
	s, err := w.session(ctx, c.repository.Host)
	if err != nil {
		return ours{}, err
	}
	earlier, err := oursOn(ctx, s, c.repository, callback, c.title)
	if err != nil {
		return ours{}, err
	}
	if !c.relink {
		if err := earlier.remove(ctx, s, c.repository); err != nil {
			return ours{}, err
		}
	}
	if _, err := s.RegisterPushHook(ctx, c.repository, callback, c.hook); err != nil {
		return ours{}, err
	}
	_, err = s.InstallDeployKey(ctx, c.repository, c.title, c.authz)
	return earlier, err
}

// uninstall removes the webhooks and deploy keys this cloud's links installed on k.
func (w *forgeWork) uninstall(ctx context.Context, k repokey.Key, callback *url.URL, title string) error {
	s, err := w.session(ctx, k.Host)
	if err != nil {
		return err
	}
	o, err := oursOn(ctx, s, k, callback, title)
	if err != nil {
		return err
	}
	return o.remove(ctx, s, k)
}

// relinkPoll is how often settle asks the cloud whether it has proven a relink.
const relinkPoll = 500 * time.Millisecond

// relinking is a repository whose relink the cloud has yet to prove: the
// credentials it waits with, and this cloud's earlier webhook and deploy key there,
// which serve until the cloud has proven the new ones.
type relinking struct {
	key         repokey.Key
	credentials string
	earlier     ours
}

// settled is how relinks ended: proven, their earlier webhook and deploy key
// deleted; still waiting when the wait ran out, the earlier ones left serving; or
// replaced by another relink or an unlink, which deletes what it replaces.
type settled struct {
	proven, waiting, replaced []repokey.Key
}

// settle waits, for as long as wait, for the cloud to prove each relink, and
// deletes the earlier webhook and deploy key of each it proves.
func (w *forgeWork) settle(ctx context.Context, orgs authv1connect.OrgServiceClient, project string, rs []relinking, wait time.Duration) (settled, error) {
	var out settled
	until, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	tick := time.NewTicker(relinkPoll)
	defer tick.Stop()
poll:
	for len(rs) > 0 {
		resp, err := orgs.ListLinks(until, connect.NewRequest(&authv1.ListLinksRequest{Project: project}))
		if err != nil {
			if until.Err() == nil {
				return out, err
			}
			break
		}
		links := resp.Msg.GetLinks()
		var still []relinking
		for _, r := range rs {
			i := slices.IndexFunc(links, func(l *authv1.RepositoryLink) bool { return l.GetRepository() == r.key.String() })
			switch {
			case i >= 0 && links[i].GetCredentials() == r.credentials:
				s, err := w.session(ctx, r.key.Host)
				if err != nil {
					return out, err
				}
				if err := r.earlier.remove(ctx, s, r.key); err != nil {
					return out, fmt.Errorf("deleting this cloud's earlier webhook and deploy key on %s: %w", r.key, err)
				}
				out.proven = append(out.proven, r.key)
			case i >= 0 && links[i].GetRelink() == r.credentials:
				still = append(still, r)
			default:
				out.replaced = append(out.replaced, r.key)
			}
		}
		if rs = still; len(rs) == 0 {
			break
		}
		select {
		case <-until.Done():
			break poll
		case <-tick.C:
		}
	}
	for _, r := range rs {
		out.waiting = append(out.waiting, r.key)
	}
	return out, nil
}

// push pushes dir's HEAD to st's default branch over https with the forge
// credential, and returns the commit pushed. A directory that is not a git
// repository yet becomes one, with everything in it as the first commit and
// the repository as its origin; one that is, is pushed as it stands.
func (w *forgeWork) push(ctx context.Context, dir string, st repoState) (string, error) {
	s, err := w.session(ctx, st.key.Host)
	if err != nil {
		return "", err
	}
	addr, err := s.CloneAddress(st.key, forge.HTTPS)
	if err != nil {
		return "", err
	}
	branch := st.defaultBranch
	if branch == "" {
		branch = "main"
	}
	g := gitIn{dir: dir, auth: basicAuth(addr.HTTPUsername, string(w.tokens[st.key.Host].Expose()))}
	if _, err := os.Stat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
		for _, args := range [][]string{
			{"init", "-q", "-b", branch},
			{"add", "-A"},
			{"commit", "-q", "-m", "tau project"},
			{"remote", "add", "origin", addr.URL},
		} {
			if _, err := g.run(ctx, args...); err != nil {
				return "", err
			}
		}
	}
	if _, err := g.run(ctx, "push", "-q", addr.URL, "HEAD:refs/heads/"+branch); err != nil {
		return "", err
	}
	head, err := g.run(ctx, "rev-parse", "HEAD")
	return strings.TrimSpace(head), err
}

func basicAuth(user, token string) string {
	if user == "" {
		user = "x-access-token"
	}
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+token))
}

// gitIn runs git in a directory. The credential travels in the environment,
// never in the arguments or the remote URL, so it lands in no process list,
// .git/config or error message.
type gitIn struct {
	dir, auth string
}

func (g gitIn) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: "+g.auth,
		"GIT_CONFIG_KEY_1=credential.helper", "GIT_CONFIG_VALUE_1=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
