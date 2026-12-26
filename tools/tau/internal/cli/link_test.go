package cli

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

// linkTester is a tester signed in through a fake forge, whose credential the
// sign-in handed back, with a project in its directory made on the cloud.
func linkTester(t *testing.T) (*tester, *fake.Forge, string) {
	return linkTesterOn(t, fake.New(fake.GitHubLike))
}

func linkTesterOn(t *testing.T, f *fake.Forge) (*tester, *fake.Forge, string) {
	x := newTester(t)
	reg, err := f.Registry(forge.Policy{AllowInsecureCallback: true})
	require.NoError(t, err)
	x.forges = reg
	x.stdin = f.TokenString() + "\n"
	x.ok("login", "--cloud", "test.example", "--auth", x.f.srv.URL, "--plm", x.f.srv.URL, "--name", "dev", "--sso", f.Host(), "--paste")
	x.stdin = ""
	x.ok("init", "shop", "--dir", x.dir)
	return x, f, x.made("shop")
}

// made makes the project name in the tester's directory, and is its id.
func (x *tester) made(name string) string {
	x.t.Helper()
	x.ok("project", "create", name, "--dir", x.dir)
	l, err := config.ReadLink(x.dir)
	require.NoError(x.t, err)
	return l.ProjectID
}

func hookOf(id string) string { return "https://forge.cloud.example/hook/" + id }

func titleOf(id string) string { return "tau forge.cloud.example " + id }

// hooksOn is what the fake forge holds on key: the hooks and the deploy keys.
func hooksOn(t *testing.T, x *tester, f *fake.Forge, key repokey.Key) ([]forge.InstalledPushHook, []forge.InstalledDeployKey) {
	t.Helper()
	s, err := x.forges.For(key, f.Token())
	require.NoError(t, err)
	hooks, err := s.ListPushHooks(context.Background(), key)
	require.NoError(t, err)
	keys, err := s.ListDeployKeys(context.Background(), key)
	require.NoError(t, err)
	return hooks, keys
}

func TestAProjectIsMadeOnTheCloudAndBindsTheDirectory(t *testing.T) {
	x, _, id := linkTester(t)
	l, err := config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Equal(t, config.Link{ProjectID: id, Name: "dev/default/shop"}, *l, "made in the caller's own org, in its default space")

	var listed []projectJSON
	require.NoError(t, json.Unmarshal([]byte(x.ok("projects", "-o", "json")), &listed))
	require.Equal(t, []projectJSON{{ID: id, Org: "dev", Space: "default", Name: "shop"}}, listed)
	require.Contains(t, x.ok("projects"), "dev/default/shop")

	require.NotZero(t, x.run("project", "create", "shop", "--dir", t.TempDir()).code, "a name is unique in its space")
	require.Contains(t, x.run("project", "create", "other", "--org", "nobody").stderr, "not found")
	require.Contains(t, x.ok("projects", "--org", "dev", "--space", "default"), "dev/default/shop")
}

func TestLinkInstallsEverythingFromTheClient(t *testing.T) {
	x, f, id := linkTester(t)
	cfg, code := f.Keys().Admin, f.Keys().Deletable

	out := x.ok("link", "--dir", x.dir, "https://"+cfg.String()+".git", code.String())
	require.Contains(t, out, "linked as the main repository "+cfg.String())
	require.Contains(t, out, "installed a webhook and a read-only deploy key on "+code.String())
	require.Contains(t, out, "pending until the cloud proves the link")

	require.Len(t, x.f.linksOf(id), 2)
	for _, k := range []repokey.Key{cfg, code} {
		require.Len(t, x.f.hookSecret(id, k), forge.SecretSize)
		require.Contains(t, x.f.deployKey(id, k), "OPENSSH PRIVATE KEY")
		hooks, keys := hooksOn(t, x, f, k)
		require.Len(t, hooks, 1)
		require.Equal(t, hookOf(id), hooks[0].Callback, "aimed at the cloud's own name for its forge service")
		require.Len(t, keys, 1)
		require.Equal(t, titleOf(id), keys[0].Title, "named for the cloud and the project")
	}
	require.NotEqual(t, x.f.hookSecret(id, cfg), x.f.hookSecret(id, code), "one secret per repository")
	require.True(t, f.LastDeployKeyReadOnly())

	for _, c := range x.f.calls {
		require.NotContains(t, c, "/link/")
		require.NotContains(t, c, "/forges/")
		require.NotContains(t, c, "/secrets/", "the credentials go to auth, not through plm")
		require.NotContains(t, c, controlv1connect.SecretServiceName, "nor through control")
	}

	l, err := config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Equal(t, id, l.ProjectID)
	require.Equal(t, []string{cfg.String(), code.String()}, l.Repositories)
	golden(t, "status-linked-empty", strings.ReplaceAll(x.ok("status", "--dir", x.dir), x.f.srv.URL, "URL"))
}

func TestLinkCreatesOrgOwnedRepositories(t *testing.T) {
	x, f, _ := linkTester(t)
	cfg := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop-config"}
	code := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "billing.service"}

	r := x.run("link", "--dir", x.dir, cfg.String())
	require.NotZero(t, r.code, "a repository that is not there is not created unasked")
	require.Contains(t, r.stderr, "reading "+cfg.String())

	out := x.ok("link", "--create", "--dir", x.dir, cfg.String(), code.String())
	require.Contains(t, out, "created "+cfg.String())
	require.Contains(t, out, "linked as the main repository "+cfg.String())
	require.NotEqual(t, "fake-user", cfg.Owner)
	hooks, _ := hooksOn(t, x, f, code)
	require.Len(t, hooks, 1)

	// Somewhere this credential may not create is the forge's refusal.
	r = x.run("link", "--create", "--dir", x.dir, f.Keys().Uncreatable.String())
	require.Contains(t, r.stderr, "creating "+f.Keys().Uncreatable.String())
}

func TestLinkANestedGitLabGroup(t *testing.T) {
	x, f, id := linkTesterOn(t, fake.New(fake.GitLabLike))
	deep := f.Keys().Deep
	fresh := repokey.Key{Host: f.Host(), Owner: deep.Owner, Name: "fresh"}
	require.Contains(t, deep.Owner, "/")

	out := x.ok("link", "--create", "--dir", x.dir, deep.String(), fresh.String())
	require.Contains(t, out, "created "+fresh.String())
	l, err := config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Equal(t, []string{deep.String(), fresh.String()}, l.Repositories)
	hooks, _ := hooksOn(t, x, f, deep)
	require.Equal(t, hookOf(id), hooks[0].Callback)
}

// A repository linked again before the cloud proved it is relinked at once:
// its earlier webhook and deploy key, which serve nothing yet, go first.
func TestARelinkOfAPendingLinkReplacesItsWebhookAndDeployKey(t *testing.T) {
	x, f, id := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	first, firstKeys := hooksOn(t, x, f, cfg)
	secret, key := x.f.hookSecret(id, cfg), x.f.deployKey(id, cfg)

	out := x.ok("link", "--dir", x.dir, cfg.String())
	require.Contains(t, out, "linked as the main repository "+cfg.String())
	require.Contains(t, out, "deleted this cloud's earlier webhook and deploy key on "+cfg.String())
	require.Contains(t, out, "pending until the cloud proves the link")
	after, afterKeys := hooksOn(t, x, f, cfg)
	require.Len(t, after, 1)
	require.Len(t, afterKeys, 1)
	require.NotEqual(t, first[0].Handle, after[0].Handle)
	require.NotEqual(t, firstKeys[0].Handle, afterKeys[0].Handle)
	require.NotEqual(t, secret, x.f.hookSecret(id, cfg))
	require.NotEqual(t, key, x.f.deployKey(id, cfg))
	require.Empty(t, x.f.relinkOf(id, cfg))
	hooks, keys := x.f.kept(id, cfg)
	require.Equal(t, [2]int{2, 1}, [2]int{hooks, keys}, "the hook secret replaced is kept for its grace, its deploy key is not")
	l, err := config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Equal(t, []string{cfg.String()}, l.Repositories)
}

// relinkWatch is what a relink's link was while the cloud waited to prove it: what
// was installed at the forge, and the deploy key the link served with.
type relinkWatch struct {
	hooks, keys int
	serving     string
	err         error
}

// proveOnceInstalled waits until project's link of k waits on a relink and n
// webhooks and deploy keys are installed, the relink's beside the earlier ones,
// notes what the link serves with meanwhile, and has the cloud prove the relink, as
// forge does once the new webhook and deploy key work.
func proveOnceInstalled(x *tester, f *fake.Forge, id string, k repokey.Key, n int) <-chan relinkWatch {
	out := make(chan relinkWatch, 1)
	go func() {
		ctx := x.t.Context()
		s, err := x.forges.For(k, f.Token())
		if err != nil {
			out <- relinkWatch{err: err}
			return
		}
		for {
			hooks, err := s.ListPushHooks(ctx, k)
			if err != nil {
				out <- relinkWatch{err: err}
				return
			}
			keys, err := s.ListDeployKeys(ctx, k)
			if err != nil {
				out <- relinkWatch{err: err}
				return
			}
			if relink := x.f.relinkOf(id, k); relink != "" && len(hooks) == n && len(keys) == n {
				w := relinkWatch{hooks: len(hooks), keys: len(keys), serving: x.f.deployKey(id, k)}
				w.err = x.f.orgs.ProveRelink(ctx, id, k.String(), relink)
				out <- w
				return
			}
			select {
			case <-ctx.Done():
				out <- relinkWatch{err: ctx.Err()}
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return out
}

// A RELINK OF A PROVEN LINK KEEPS THE LINK SERVING: the new webhook and deploy
// key are installed beside the earlier ones, which serve until the cloud proves the
// new ones, and go only once it has.
func TestARelinkOfAProvenLinkDeletesTheEarlierOnesOnceTheCloudProvesIt(t *testing.T) {
	x, f, id := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	require.NoError(t, x.f.orgs.Prove(t.Context(), id, cfg.String()))
	first, firstKeys := hooksOn(t, x, f, cfg)
	key := x.f.deployKey(id, cfg)

	watched := proveOnceInstalled(x, f, id, cfg, 2)
	out := x.ok("link", "--dir", x.dir, cfg.String())
	w := <-watched
	require.NoError(t, w.err)
	require.Equal(t, relinkWatch{hooks: 2, keys: 2, serving: key}, w, "the earlier ones served while the cloud waited")

	require.Contains(t, out, "relinked "+cfg.String())
	require.Contains(t, out, "the cloud proved the new webhook and deploy key; deleted this cloud's earlier ones on "+cfg.String())
	require.NotContains(t, out, "pending until the cloud proves the link")
	after, afterKeys := hooksOn(t, x, f, cfg)
	require.Len(t, after, 1)
	require.Len(t, afterKeys, 1)
	require.NotEqual(t, first[0].Handle, after[0].Handle)
	require.NotEqual(t, firstKeys[0].Handle, afterKeys[0].Handle)
	require.NotEqual(t, key, x.f.deployKey(id, cfg))
	require.Empty(t, x.f.relinkOf(id, cfg))
	hooks, keys := x.f.kept(id, cfg)
	require.Equal(t, [2]int{2, 1}, [2]int{hooks, keys}, "the hook secret replaced is kept for its grace, its deploy key is not")
}

// A relink the cloud has not proven when the wait runs out leaves the earlier
// webhook and deploy key installed and serving; the next relink, proven, deletes
// every earlier one.
func TestARelinkTheCloudHasNotProvenLeavesTheEarlierOnesServing(t *testing.T) {
	x, f, id := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	require.NoError(t, x.f.orgs.Prove(t.Context(), id, cfg.String()))
	key := x.f.deployKey(id, cfg)

	var got linkOutput
	require.NoError(t, json.Unmarshal([]byte(x.ok("link", "--dir", x.dir, "--wait", "50ms", "-o", "json", cfg.String())), &got))
	require.Equal(t, []string{cfg.String()}, got.Relinking)
	require.Contains(t, x.ok("link", "--dir", x.dir, "--wait", "0s", cfg.String()), "has not proved the new webhook and deploy key on "+cfg.String())
	hooks, keys := hooksOn(t, x, f, cfg)
	require.Len(t, hooks, 3)
	require.Len(t, keys, 3)
	require.Equal(t, key, x.f.deployKey(id, cfg), "the link serves with what it had")
	kh, kk := x.f.kept(id, cfg)
	require.Equal(t, [2]int{2, 2}, [2]int{kh, kk}, "a relink replaced is dropped")

	watched := proveOnceInstalled(x, f, id, cfg, 4)
	require.Contains(t, x.ok("link", "--dir", x.dir, cfg.String()), "deleted this cloud's earlier ones on "+cfg.String())
	require.NoError(t, (<-watched).err)
	hooks, keys = hooksOn(t, x, f, cfg)
	require.Len(t, hooks, 1)
	require.Len(t, keys, 1)
}

// A relink replaced by another while it waits, or by an unlink, deletes nothing:
// what replaced it deletes what it replaces.
func TestARelinkReplacedWhileItWaitsDeletesNothing(t *testing.T) {
	x, f, id := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	require.NoError(t, x.f.orgs.Prove(t.Context(), id, cfg.String()))

	done := make(chan error, 1)
	go func() {
		ctx := x.t.Context()
		for x.f.relinkOf(id, cfg) == "" {
			select {
			case <-ctx.Done():
				done <- ctx.Err()
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		_, err := x.f.orgs.LinkRepository(ctx, x.f.someone(), id, cfg.String(), []byte("elsewhere"), "elsewhere")
		done <- err
	}()
	out := x.ok("link", "--dir", x.dir, "--wait", "10s", cfg.String())
	require.NoError(t, <-done)
	require.Contains(t, out, cfg.String()+" was relinked again or unlinked meanwhile")
	hooks, keys := hooksOn(t, x, f, cfg)
	require.Len(t, hooks, 2)
	require.Len(t, keys, 2)
}

// A relink by hand says the earlier webhook and deploy key serve until the cloud
// proves the new ones.
func TestAManualRelinkSaysTheEarlierOnesServeUntilProven(t *testing.T) {
	x, f, id := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	require.NoError(t, x.f.orgs.Prove(t.Context(), id, cfg.String()))

	out := x.ok("link", "--manual", "--dir", x.dir, cfg.String())
	require.Contains(t, out, "relinked "+cfg.String())
	require.Contains(t, out, "delete them once it has")
	require.NotContains(t, out, "pending until the cloud proves the link")
	require.NotEmpty(t, x.f.relinkOf(id, cfg))
	hooks, _ := hooksOn(t, x, f, cfg)
	require.Len(t, hooks, 1, "--manual installs nothing")
}

func TestLinkManualPrintsWhatToInstall(t *testing.T) {
	x, f, id := linkTester(t)

	type installJSON struct {
		Repository, Webhook, Secret string
		DeployKey                   string `json:"deploy_key"`
	}
	type linkAnswer struct {
		ProjectID string        `json:"project_id"`
		Install   []installJSON `json:"install"`
	}
	var out linkAnswer
	cfg := f.Keys().Admin
	require.NoError(t, json.Unmarshal([]byte(x.ok("link", "--manual", "--dir", x.dir, cfg.String(), "-o", "json")), &out))
	require.Equal(t, id, out.ProjectID)
	require.Len(t, out.Install, 1)
	require.Equal(t, hookOf(id), out.Install[0].Webhook)
	require.True(t, strings.HasPrefix(out.Install[0].DeployKey, "ssh-ed25519 "))
	wire, err := forge.SchemeHubSHA256.Wire(forge.SecretFrom(x.f.hookSecret(id, cfg)))
	require.NoError(t, err)
	require.Equal(t, wire, out.Install[0].Secret)
	require.Empty(t, f.LastHookWire(), "--manual sends nothing to the forge")

	require.Contains(t, x.ok("link", "--manual", "--dir", x.dir, f.Keys().Deletable.String()), "Install these yourself")
	require.Contains(t, x.run("link", "--manual", "--create", "--dir", x.dir, cfg.String()).stderr, "--manual touches no forge")
}

func TestLinkRefusals(t *testing.T) {
	x, f, _ := linkTester(t)
	require.Contains(t, x.run("link", "--dir", t.TempDir(), f.Keys().Admin.String()).stderr, "tau project create")
	require.NotZero(t, x.run("link", "--dir", x.dir, "nope").code)
	require.NotZero(t, x.run("link", "--dir", x.dir, f.Keys().Admin.String(), "::").code)
	require.Contains(t, x.run("link", "--dir", x.dir).stderr, "name a repository")
	require.Contains(t, x.run("link", "--dir", x.dir, "--project", "no-such-project", f.Keys().Admin.String()).stderr, "not found")

	require.NotZero(t, x.run("link", "--dir", x.dir, f.Keys().NoAccess.String()).code)
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Writable.String()).stderr, "takes admin")
	require.NotZero(t, x.run("link", "--dir", x.dir, "codeberg.org/acme/cfg").code)
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Admin.String(), "--callback", "ftp://x").stderr, "not an http(s) URL")

	f.Break()
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Admin.String()).stderr, "reading")
	f.Unbreak()
	require.Empty(t, x.f.secrets, "nothing was linked")

	x.interactive = true
	x.prompter.answers = []string{f.Keys().Admin.String()}
	x.ok("link", "--dir", x.dir)
}

func TestLinkCallback(t *testing.T) {
	x, f, id := linkTester(t)
	x.f.fqdn = ""
	r := x.run("link", "--dir", x.dir, f.Keys().Admin.String())
	require.Contains(t, r.stderr, "--callback")

	x.ok("link", "--dir", x.dir, f.Keys().Admin.String(), "--callback", "http://127.0.0.1:9/hook/"+id)
	hooks, _ := hooksOn(t, x, f, f.Keys().Admin)
	require.Equal(t, "http://127.0.0.1:9/hook/"+id, hooks[0].Callback)
}

func TestLinkNeedsAForgeCredential(t *testing.T) {
	x := newTester(t)
	f := fake.New(fake.GitHubLike)
	reg, err := f.Registry(forge.Policy{})
	require.NoError(t, err)
	x.forges = reg
	x.ok("init", "shop", "--dir", x.dir)
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Admin.String()).stderr, "tau login")

	x.login()
	x.made("shop")
	r := x.run("link", "--dir", x.dir, f.Keys().Admin.String())
	require.Contains(t, r.stderr, "tau forge connect "+f.Host())

	t.Setenv(config.EnvToken, "tok-bad")
	r = x.run("link", "--manual", "--dir", x.dir, f.Keys().Admin.String())
	require.Contains(t, r.stderr, "unauthenticated")
}

func TestLinkRenewsAnExpiredForgeCredential(t *testing.T) {
	x := newTester(t)
	f := fake.New(fake.GitHubLike)
	reg, err := f.Registry(forge.Policy{})
	require.NoError(t, err)
	x.forges = reg
	x.f.auth.forgeExpires = 1
	x.stdin = f.TokenString() + "\n"
	x.ok("login", "--cloud", "test.example", "--auth", x.f.srv.URL, "--plm", x.f.srv.URL, "--name", "dev", "--sso", f.Host(), "--paste")
	x.ok("init", "shop", "--dir", x.dir)
	x.made("shop")

	x.ok("link", "--dir", x.dir, f.Keys().Admin.String())
	require.Equal(t, 1, x.f.auth.renewed)
	got := x.profile().Forges[f.Host()]
	require.Greater(t, got.Expires, int64(1))
	require.Equal(t, "forge-refresh", got.Refresh, "a renewal without a new refresh token keeps the old one")

	cfg := loadTestConfig(t)
	p := cfg.Profiles[cfg.Current]
	tok := p.Forges[f.Host()]
	tok.Expires, tok.Refresh = 1, "revoked"
	p.Forges[f.Host()] = tok
	cfg.Profiles[cfg.Current] = p
	require.NoError(t, cfg.Save())
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Deletable.String()).stderr, "renewing your "+f.Host()+" credential")

	tok.Refresh = ""
	p.Forges[f.Host()] = tok
	require.NoError(t, cfg.Save())
	require.Contains(t, x.run("link", "--dir", x.dir, f.Keys().Deletable.String()).stderr, "cannot be renewed")
}

func loadTestConfig(t *testing.T) *config.Config {
	t.Helper()
	path, err := config.Path()
	require.NoError(t, err)
	cfg, err := config.Load(path)
	require.NoError(t, err)
	return cfg
}

// Unlinking takes the main repository last, and removes the link's credentials
// from the cloud and its webhook and deploy key from the forge.
func TestUnlinkRemovesTheLinkAndWhatItInstalled(t *testing.T) {
	x, f, id := linkTester(t)
	cfg, code := f.Keys().Admin, f.Keys().Deletable
	x.ok("link", "--dir", x.dir, cfg.String(), code.String())

	r := x.run("unlink", "--dir", x.dir, cfg.String())
	require.NotZero(t, r.code)
	require.Contains(t, r.stderr, "unlinked last")

	out := x.ok("unlink", "--dir", x.dir, code.String())
	require.Contains(t, out, "removed its webhook and deploy key")
	hooks, keys := hooksOn(t, x, f, code)
	require.Empty(t, hooks)
	require.Empty(t, keys)
	require.Nil(t, x.f.hookSecret(id, code), "an unlinked repository's hook secret is kept")
	require.Empty(t, x.f.deployKey(id, code), "an unlinked repository's deploy key is kept")
	l, err := config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Equal(t, []string{cfg.String()}, l.Repositories)

	x.ok("unlink", "--dir", x.dir, cfg.String())
	require.Empty(t, x.f.linksOf(id))
	l, err = config.ReadLink(x.dir)
	require.NoError(t, err)
	require.Empty(t, l.Repositories)

	require.Contains(t, x.run("unlink", "--dir", x.dir, cfg.String()).stderr, "not found")
	require.NotZero(t, x.run("unlink", "--dir", x.dir, "nope").code)
	require.Contains(t, x.run("unlink", "--dir", t.TempDir(), cfg.String()).stderr, "tau project create")
}

// A webhook and deploy key an earlier link of this project left at the forge are
// replaced when the repository is linked again.
func TestALinkReplacesWhatAnEarlierLinkLeft(t *testing.T) {
	x, f, _ := linkTester(t)
	cfg := f.Keys().Admin
	x.ok("link", "--dir", x.dir, cfg.String())
	first, firstKeys := hooksOn(t, x, f, cfg)
	require.Contains(t, x.ok("unlink", "--manual", "--dir", x.dir, cfg.String()), "unlinked")
	left, _ := hooksOn(t, x, f, cfg)
	require.Equal(t, first, left, "--manual removes nothing at the forge")

	out := x.ok("link", "--dir", x.dir, cfg.String())
	require.Contains(t, out, "deleted this cloud's earlier webhook and deploy key")
	after, afterKeys := hooksOn(t, x, f, cfg)
	require.Len(t, after, 1)
	require.Len(t, afterKeys, 1)
	require.NotEqual(t, first[0].Handle, after[0].Handle)
	require.NotEqual(t, firstKeys[0].Handle, afterKeys[0].Handle)
}

func TestLinkStopsWhereItFails(t *testing.T) {
	x, f, _ := linkTester(t)
	x.f.failSecrets = true
	r := x.run("link", "--dir", x.dir, f.Keys().Admin.String())
	require.Contains(t, r.stderr, "auth's credentials are not kept")
	require.Empty(t, f.LastHookWire())
}

func TestNoProjectsYet(t *testing.T) {
	x := newTester(t)
	x.login()
	require.Contains(t, x.ok("projects"), "no projects yet")
	require.Equal(t, "[]\n", x.ok("projects", "-o", "json"))
}

func TestLinkPushesTheProject(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
	served, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { served.Close() })
	x, f, _ := linkTesterOn(t, served.Forge)
	cfg := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop"}

	var out linkOutput
	require.NoError(t, json.Unmarshal([]byte(x.ok("link", "--create", "--push", "--dir", x.dir, cfg.String(), "-o", "json")), &out))
	require.Len(t, out.Pushed, 40)
	remoteHead := func(k repokey.Key) string {
		ls := exec.Command("git", "-c", "http.extraHeader=Authorization: "+basicAuth("x-access-token", f.TokenString()), "ls-remote", "http://"+k.String()+".git", "refs/heads/main")
		ls.Dir = t.TempDir()
		got, err := ls.CombinedOutput()
		require.NoError(t, err, string(got))
		return string(got)
	}
	require.True(t, strings.HasPrefix(remoteHead(cfg), out.Pushed))

	gitconfig, err := os.ReadFile(filepath.Join(x.dir, ".git", "config"))
	require.NoError(t, err)
	require.NotContains(t, string(gitconfig), f.TokenString())

	// A directory that is a repository already is pushed as it stands.
	require.NoError(t, os.WriteFile(filepath.Join(x.dir, "NOTES"), []byte("x"), 0o644))
	g := gitIn{dir: x.dir}
	_, err = g.run(context.Background(), "add", "NOTES")
	require.NoError(t, err)
	_, err = g.run(context.Background(), "commit", "-q", "-m", "notes")
	require.NoError(t, err)
	x.made("shop-two")
	other := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop-two"}
	require.NoError(t, json.Unmarshal([]byte(x.ok("link", "--create", "--push", "--dir", x.dir, other.String(), "-o", "json")), &out))
	head, err := g.run(context.Background(), "rev-parse", "HEAD")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSpace(head), out.Pushed)
	require.True(t, strings.HasPrefix(remoteHead(other), out.Pushed))

	require.Contains(t, x.run("link", "--push", "--dir", x.dir, f.Keys().Admin.String()).stderr, "main repository", "a repository linked after the main one is not pushed to")

	_, err = g.run(context.Background(), "no-such-command")
	require.Error(t, err)
}
