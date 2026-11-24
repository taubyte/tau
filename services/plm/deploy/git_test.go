package deploy_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	forge "github.com/taubyte/tau/services/forge/client"
	"github.com/taubyte/tau/services/forge/client/fake"
	"github.com/taubyte/tau/services/plm/deploy"
)

// at is one address for every repository, over either protocol.
type at forge.Address

func (a at) Address(string, forge.Protocol) (forge.Address, error) { return forge.Address(a), nil }

// unreached is a forge that holds nothing, and remembers who was asked of it.
type unreached struct{ asked []string }

func (u *unreached) Checkout(_ context.Context, _, key, _, _ string) (string, func(), error) {
	u.asked = append(u.asked, key)
	return "", nil, errors.New("not at this forge")
}

// repository stands up a real repository with two commits, so the clone is shown
// to read the commit, not the head.

func repository(t *testing.T) (path string, first, second string) {
	t.Helper()

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	path = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = path
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_AUTHOR_DATE=2020-01-01T00:00:00Z",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t", "GIT_COMMITTER_DATE=2020-01-01T00:00:00Z",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}

	run("init", "-q", "-b", "main")

	// The first commit is the vocabulary's own project.
	copyInto(t, basicFixture, path)
	run("add", "-A")
	run("commit", "-q", "-m", "the project")
	first = run("rev-parse", "HEAD")

	// The second moves its zone, and the certificate for the zone's names with it,
	// and is what the branch points at afterwards.
	require.NoError(t, os.WriteFile(filepath.Join(path, "zone", "example_com.yaml"),
		[]byte("id: ef9d2190-bc23-8f1f-b2bd-795167dbb307\nfqdn: moved.example\ninject:\n    - name: shop\n      to:\n          gateway: shop\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(path, "certificate", "example_com.yaml"),
		[]byte("id: acf7165f-ade1-4fc1-b70e-917c900b3cb8\nnames: [moved.example, \"*.moved.example\"]\n"), 0o644))
	run("add", "-A")
	run("commit", "-q", "-m", "moved")
	second = run("rev-parse", "HEAD")

	return path, first, second
}

func TestACloneReadsTheCommitAndNotTheBranch(t *testing.T) {
	path, first, second := repository(t)
	require.NotEqual(t, first, second)

	clone := deploy.NewClone(nil, deploy.WithAddress(at(forge.Address{URL: path})))

	for name, want := range map[string]string{first: "example.com", second: "moved.example"} {
		dir, done, err := clone.Checkout(t.Context(), testProject, "local/repo", "main", name)
		require.NoError(t, err)

		zone, err := os.ReadFile(filepath.Join(dir, "zone", "example_com.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(zone), want)

		// AND IT LEAVES NOTHING BEHIND. A build reads a stranger's repository;
		// one left next to the node's data is how one build sees another's.
		done()
		_, err = os.Stat(dir)
		require.True(t, os.IsNotExist(err), "the checkout outlived its release")
	}
}

func TestACommitThatIsNotThere(t *testing.T) {
	path, _, _ := repository(t)
	clone := deploy.NewClone(nil, deploy.WithAddress(at(forge.Address{URL: path})))

	_, _, err := clone.Checkout(t.Context(), testProject, "local/repo", "main",
		"1111111111111111111111111111111111111111")
	require.ErrorContains(t, err, "the repository does not hold 1111111")

	_, _, err = clone.Checkout(t.Context(), testProject, "local/repo", "main", "")
	require.ErrorContains(t, err, "names no commit")

	_, _, err = clone.Checkout(t.Context(), testProject, "local/repo", "main",
		"0000000000000000000000000000000000000000")
	require.ErrorContains(t, err, "not a commit")
}

func TestAMirrorIsWhereTheRepositoriesItHoldsAreClonedFrom(t *testing.T) {
	path, first, second := repository(t)
	base := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "github.com", "acme"), 0o755))
	require.NoError(t, os.Rename(path, filepath.Join(base, "github.com", "acme", "app")))
	elsewhere := &unreached{}
	clone := deploy.NewMirror("file://"+base+"/", elsewhere)

	dir, done, err := clone.Checkout(t.Context(), testProject, "github.com/Acme/App", "main", first)
	require.NoError(t, err)
	zone, err := os.ReadFile(filepath.Join(dir, "zone", "example_com.yaml"))
	require.NoError(t, err)
	require.Contains(t, string(zone), "example.com", "the commit asked, read from the mirror")
	done()

	dir, done, err = clone.Checkout(t.Context(), testProject, "github.com/acme/app", "main", second)
	require.NoError(t, err)
	done()
	require.Empty(t, elsewhere.asked, "a repository the mirror holds is read from it")

	_, _, err = clone.Checkout(t.Context(), testProject, "github.com/acme/elsewhere", "main", first)
	require.ErrorContains(t, err, "not at this forge")
	require.Equal(t, []string{"github.com/acme/elsewhere"}, elsewhere.asked, "a repository the mirror holds no folder for is its forge's")
	_, _, err = clone.Checkout(t.Context(), testProject, "", "main", first)
	require.ErrorContains(t, err, "not at this forge", "a key that is no repository is held by no folder")
}

func TestAPushOfARealRepositoryDeploys(t *testing.T) {
	path, first, second := repository(t)
	r := registry(t)

	clone := deploy.NewClone(nil, deploy.WithAddress(at(forge.Address{URL: path})))
	d, err := deploy.New(
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithProjects(projects{config: "github.com/acme/shop-config"}),
		deploy.WithCheckout(clone),
		deploy.WithManifests(r),
		deploy.WithDomains(provenAll()),
		deploy.WithAllocator(&zoned{zone: "acme.example"}),
	)
	require.NoError(t, err)

	var log out
	w := work()
	w.CommitSHA = first
	require.NoError(t, pushed(t.Context(), d, w, &log))

	project, environment, err := r.ResolveHost(t.Context(), "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, shopID, project)
	require.Equal(t, "prod", environment)

	// The second commit moved the zone, so the deployment answers on a
	// different name — and the revision moved with it.
	w.CommitSHA = second
	require.NoError(t, pushed(t.Context(), d, w, &log))

	pointer, err := r.Resolve(t.Context(), shopID, "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(2), pointer.Revision)

	_, _, err = r.ResolveHost(t.Context(), "shop.moved.example")
	require.NoError(t, err)
}

func TestHowACloudReachesARepository(t *testing.T) {
	address, err := deploy.HTTPS{}.Address("github.com/acme/shop", forge.HTTPS)
	require.NoError(t, err)
	require.Equal(t, forge.Address{URL: "https://github.com/acme/shop.git"}, address)
	_, err = deploy.HTTPS{}.Address("", forge.HTTPS)
	require.Error(t, err)
	_, err = deploy.HTTPS{}.Address("github.com/acme/shop", forge.SSH)
	require.ErrorContains(t, err, "no forge is bound", "a bare https address has no ssh answer to give")

	f := fake.New(fake.GitHubLike)
	forges, err := f.Registry(forge.Policy{})
	require.NoError(t, err)
	forged := deploy.Forged{Forges: forges}

	address, err = forged.Address(f.Keys().Writable.String(), forge.SSH)
	require.NoError(t, err)
	require.NotEmpty(t, address.SSHAccount, "an ssh address says which account a key authenticates as")
	require.NotEmpty(t, address.URL)

	anonymous, err := forged.Address(f.Keys().Writable.String(), forge.HTTPS)
	require.NoError(t, err)
	require.Empty(t, anonymous.SSHAccount, "an https address authenticates as nobody")
	require.True(t, strings.HasPrefix(anonymous.URL, "https://"), "the forge's own https clone url, got %q", anonymous.URL)

	_, err = forged.Address("codeberg.org/acme/shop", forge.SSH)
	var none *forge.NoDriverError
	require.ErrorAs(t, err, &none, "a host no forge is bound to is not reached by guessing")

	_, err = forged.Address("", forge.HTTPS)
	require.ErrorContains(t, err, "not a repository")
}

// keys stands in for auth's deploy keys, one per project's link: it holds testProject's.
type keys struct {
	key string
	err error
}

func (k keys) DeployKey(_ context.Context, project, _ string) (string, error) {
	if project != testProject {
		return "", nil
	}
	return k.key, k.err
}

// testProject is the project every clone here reads for.
const testProject = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"

func TestReadingAPrivateRepository(t *testing.T) {
	path, first, _ := repository(t)
	local := deploy.WithAddress(at(forge.Address{URL: path, SSHAccount: "git"}))

	// A repository that needs no key: auth says so with an empty string and no
	// error, and the clone proceeds unauthenticated.
	dir, done, err := deploy.NewClone(keys{}, local).Checkout(t.Context(), testProject, "local/repo", "main", first)
	require.NoError(t, err)
	require.NotEmpty(t, dir)
	done()

	// AUTH FAILING IS NOT A PUBLIC REPOSITORY. Falling back to an
	// unauthenticated clone would turn an outage into a build that cannot see
	// the code and says the repository is empty.
	_, _, err = deploy.NewClone(keys{err: errors.New("auth is down")}, local).
		Checkout(t.Context(), testProject, "local/repo", "main", first)
	require.ErrorContains(t, err, "auth is down")
	require.ErrorContains(t, err, "local/repo")

	// ANOTHER PROJECT'S CLONE IS NOT HANDED THIS ONE'S KEY: a repository two
	// projects share holds a key for each.
	dir, done, err = deploy.NewClone(keys{key: "not a pem"}, local).Checkout(t.Context(), "another", "local/repo", "main", first)
	require.NoError(t, err, "another project's clone asked for its own key, which it has none of")
	done()

	// A key that is not one fails at the clone rather than being ignored.
	pinned := deploy.WithHostKeys(deploy.Pinned{"local": {hostPublicKey(t)}})
	_, _, err = deploy.NewClone(keys{key: "not a pem"}, local, pinned).
		Checkout(t.Context(), testProject, "local/repo", "main", first)
	require.ErrorContains(t, err, "parsing private key")

	// AN SSH CLONE TO A HOST NOTHING PINNED IS REFUSED, before git is asked: a
	// deploy key proves who is cloning, and only the host key proves who answered.
	_, _, err = deploy.NewClone(keys{key: "any"}, local).
		Checkout(t.Context(), testProject, "local/repo", "main", first)
	require.ErrorContains(t, err, "no ssh host key is pinned for local/repo")

	// A KEY OVER HTTPS AUTHENTICATES NOTHING, so it is refused by name rather
	// than cloned anonymously and failed as a missing repository.
	overHTTPS := deploy.WithAddress(at(forge.Address{URL: path}))
	_, _, err = deploy.NewClone(keys{key: "any"}, overHTTPS).
		Checkout(t.Context(), testProject, "local/repo", "main", first)
	require.ErrorContains(t, err, "which is not ssh")
}

func TestAKeyThatIsNotARepository(t *testing.T) {
	_, _, err := deploy.NewClone(nil).Checkout(t.Context(), testProject, "", "main", "abc")
	require.ErrorContains(t, err, "not a repository")
}

func hostPublicKey(t *testing.T) gossh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	key, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)
	return key
}

// A clone reads the commit asked, superseded or not, and refuses what it cannot
// reach: no repository, credentials it cannot read, a remote that is not there.
func TestACloneReadsOnlyWhatItReaches(t *testing.T) {
	path, first, second := repository(t)
	clone := deploy.NewClone(nil, deploy.WithAddress(at(forge.Address{URL: path})))
	for _, commit := range []string{first, second} {
		dir, done, err := clone.Checkout(t.Context(), testProject, "local/repo", "main", commit)
		require.NoError(t, err)
		require.DirExists(t, dir)
		done()
	}

	_, _, err := clone.Checkout(t.Context(), testProject, "", "main", second)
	require.ErrorContains(t, err, "not a repository")
	_, _, err = deploy.NewClone(keys{err: errors.New("auth is down")}).Checkout(t.Context(), testProject, "local/repo", "main", second)
	require.ErrorContains(t, err, "auth is down")

	missing := deploy.NewClone(nil, deploy.WithAddress(at(forge.Address{URL: filepath.Join(t.TempDir(), "nothing")})))
	_, _, err = missing.Checkout(t.Context(), testProject, "local/repo", "main", second)
	require.Error(t, err)
}
