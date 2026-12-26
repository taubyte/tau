//go:build dreaming

// Package e2e runs the CLI against a real v2 fleet: a dream cloud with two build
// nodes and a node running every private service. `tau link` works at the fake
// forge with the credential its sign-in returned; the fleet verifies deliveries
// with what the link stored and clones over the deploy key it installed.
package e2e

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	plmclient "github.com/taubyte/tau/services/plm/client"

	"github.com/taubyte/tau/pkg/clients/git/drivers"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/tools/tau/internal/cli"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

type result struct {
	code           int
	stdout, stderr string
}

// forges is what `tau link` installs on: the same fake forge the fleet
// verifies against.
var forges *forge.Registry

func tau(args ...string) result { return tauIn("", args...) }

// tauIn runs the CLI with stdin.
// until runs a command until it succeeds, and says what it last answered when it
// never does.
func until(t *testing.T, what string, run func() result) result {
	t.Helper()
	var last result
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if last = run(); last.code == 0 {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never succeeded:\nstdout: %s\nstderr: %s", what, last.stdout, last.stderr)
		}
		time.Sleep(time.Second)
	}
}

func tauIn(stdin string, args ...string) result {
	var out, errs bytes.Buffer
	code := cli.Run(cli.Env{Stdin: strings.NewReader(stdin), Stdout: &out, Stderr: &errs, HTTP: http.DefaultClient, Forges: forges}, args)
	return result{code, out.String(), errs.String()}
}

func ok(t *testing.T, args ...string) string {
	t.Helper()
	r := tau(args...)
	require.Equal(t, 0, r.code, "tau %s\nstdout: %s\nstderr: %s", strings.Join(args, " "), r.stdout, r.stderr)
	return r.stdout
}

// signUp makes the account dev on cloud, which a dream cloud lets anyone do,
// connects the forge to it, and signs in to it through the forge, as profile.
func signUp(t *testing.T, cloud at, f *fake.Served, profile string) {
	t.Helper()
	until(t, "signup", func() result {
		return tauIn("dev's password\n", append([]string{"signup", "--profile", profile, "--name", "dev", "--password-stdin"}, cloud.flags()...)...)
	})
	r := tauIn(f.TokenString()+"\n", "forge", "connect", f.Host(), "--profile", profile, "--paste")
	require.Equal(t, 0, r.code, r.stderr)
	until(t, "login", func() result {
		return tauIn(f.TokenString()+"\n", append([]string{"login", "--profile", profile, "--name", "dev", "--sso", f.Host(), "--paste"}, cloud.flags()...)...)
	})
}

// e2eName is the fleet's cloud as the CLI names it.
const e2eName = "e2e.test"

// at is a dream cloud as the CLI reaches it: dream serves each public service on
// a loopback address of its own, so the CLI is handed auth's, plm's and control's.
// forge's is where a test delivers what a git host would.
type at struct {
	auth, plm, control, forge string
	u                         *dream.Cloud
}

func (a at) flags() []string {
	return []string{"--cloud", e2eName, "--auth", a.auth, "--plm", a.plm, "--control", a.control}
}

// doors is where dream serves auth on node, plm on build, control on face and forge
// on hooks.
func doors(t *testing.T, u *dream.Cloud, node, build, face, hooks int) at {
	t.Helper()
	door := func(i int, name string) string {
		a := u.DoorAddr(u.Pids()[i], name)
		require.NotNil(t, a, "dream serves no door for %s", name)
		return "http://" + a.String()
	}
	return at{auth: door(node, service.Auth), plm: door(build, service.PLM), control: door(face, service.Control), forge: door(hooks, service.Forge), u: u}
}

// proven has each of repos' hooks for project pinged at forge's door, as a git
// host does a hook it was just given, and returns once every auth node reads each
// link proven: forge proves one on its hook's ping and a read with its deploy key.
func (a at) proven(t *testing.T, f *fake.Forge, project string, repos ...repokey.Key) {
	t.Helper()
	keys := make([]string, 0, len(repos))
	for _, repo := range repos {
		pinged := false
		for _, h := range installed(t, f, repo) {
			if !strings.HasSuffix(h.Callback, "/hook/"+project) {
				continue
			}
			resp := post(t, f, a.forge+"/hook/"+project, repo, f.HookWire(h.Handle), "")
			require.Equal(t, http.StatusAccepted, resp.StatusCode, "forge did not prove %s", repo)
			pinged = true
		}
		require.True(t, pinged, "%s holds no hook for %s", repo, project)
		keys = append(keys, repo.String())
	}
	require.NoError(t, a.u.Proven(t.Context(), project, keys...))
}

// e2eCloud is the fleet's cloud fqdn.
const e2eCloud = "tau.e2e.test"

// fleet is a dream cloud of three: index 0 runs every private service,
// the others only build. The fake forge serves git over https and
// ssh, and every node pins its ssh host key, so a build confirms and clones
// over the deploy key the CLI installed.
func fleet(t *testing.T, f *fake.Served, opts ...instance.Option) (front at, otherForge string) {
	t.Helper()
	var err error
	forges, err = f.Registry(forge.Policy{AllowInsecureCallback: true})
	require.NoError(t, err)
	t.Cleanup(func() { forges = nil })
	hash, err := auth.HashAdminPassword(adminPassword)
	require.NoError(t, err)

	u, err := dream.Start(t.Context(), t.Name(), dream.Config{
		Copies:  3,
		Options: opts,
		Genesis: map[string]map[string]string{auth.Descriptor.Name: {auth.AdminSecret: hash}},
		Configure: func(index int, c *instance.Config) {
			c.CloudFqdn = e2eCloud
			c.Forges = []drivers.Forge{{Host: f.Host(), Driver: drivers.GitHub, HostKeys: []string{f.HostKey()}, CA: f.CA()}}
			c.SetSection(service.Auth, admin(t, *c))
			if index > 0 {
				c.Services = []string{service.PLM, service.Forge}
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	// A PLM NODE THAT HAS FOUND NO OTHER answers a push it cannot route with 503, so
	// the fleet is handed over once each plm node finds the other by its protocol.
	require.Eventually(t, func() bool {
		for _, pid := range u.Pids()[1:] {
			n, found := u.Node(pid)
			if !found || len(service.Serving(n.Node, plmclient.Protocol)) != len(u.Pids())-2 {
				return false
			}
		}
		return true
	}, time.Minute, 100*time.Millisecond, "the plm nodes never found each other")
	return doors(t, u, 0, 1, 0, 1), doors(t, u, 0, 2, 0, 2).forge
}

const adminPassword = "correct horse battery"

func gitEnv(t *testing.T) {
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@example.com")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("HOME", t.TempDir())
}

func TestTheCLIAgainstARealFleet(t *testing.T) {
	t.Setenv(config.EnvPath, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(config.EnvToken, "")
	t.Setenv(config.EnvCloud, "")
	gitEnv(t)

	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	cloud, otherForge := fleet(t, f)

	// The forge sign-in hands its credential back, and the CLI keeps it.
	signUp(t, cloud, f, "owner")
	path, err := config.Path()
	require.NoError(t, err)
	cfg, err := config.Load(path)
	require.NoError(t, err)
	require.Equal(t, f.TokenString(), cfg.Profiles["owner"].Forges[f.Host()].Token)

	dir := t.TempDir()
	ok(t, "init", "shop", "--dir", dir)
	ok(t, "new", "secret", "db-url", "--dir", dir)
	require.Contains(t, ok(t, "validate", "--dir", dir), "✓ compiles")

	// THE PROJECT IS AUTH'S, made in an org's space, where auth issues its id; its
	// repositories are linked to it afterwards, the main one first.
	until(t, "org", func() result { return tau("org", "create", "acme", "--profile", "owner") })
	ok(t, "project", "create", "shop", "--org", "acme", "--profile", "owner", "--dir", dir)
	bound, err := config.ReadLink(dir)
	require.NoError(t, err)

	configRepo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop"}
	codeRepo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "payments"}
	require.NotEqual(t, "fake-user", configRepo.Owner, "owned by an organization, not the login")

	link := until(t, "link", func() result {
		return tau("link", "--profile", "owner", "--create", "--push", "--dir", dir, configRepo.String(), "-o", "json")
	})
	type linkAnswer struct {
		config.Link
		Pushed string `json:"pushed"`
	}
	var linked linkAnswer
	require.NoError(t, json.Unmarshal([]byte(link.stdout), &linked))
	require.Equal(t, bound.ProjectID, linked.ProjectID)
	require.Len(t, linked.Pushed, 40)
	wire := f.LastHookWire()
	hooks := installed(t, f.Forge, configRepo)
	require.Len(t, hooks, 1)
	require.Equal(t, "https://"+service.Forge+"."+e2eCloud+"/hook/"+linked.ProjectID, hooks[0].Callback)
	require.True(t, f.LastDeployKeyReadOnly())

	// A second repository joins the project on its own link.
	link = until(t, "link", func() result {
		return tau("link", "--profile", "owner", "--create", "--dir", dir, codeRepo.String(), "-o", "json")
	})
	require.NoError(t, json.Unmarshal([]byte(link.stdout), &linked))
	require.Equal(t, []string{configRepo.String(), codeRepo.String()}, linked.Repositories, "the main repository first")
	require.Len(t, installed(t, f.Forge, configRepo), 1)
	require.Len(t, installed(t, f.Forge, codeRepo), 1)

	// The link's credentials went to auth, and none is a developer's secret.
	listed := tau("secrets", "list", "--profile", "owner", "--dir", dir, "--env", "prod")
	for _, name := range []string{"hook", "deploy"} {
		require.NotContains(t, listed.stdout+listed.stderr, name, "a link's credential is among the project's secrets")
	}

	// NOTHING BUILDS BEFORE FORGE PROVES THE LINKS: each hook's ping, signed
	// with its secret, and a read of the repository with its deploy key.
	cloud.proven(t, f.Forge, linked.ProjectID, configRepo, codeRepo)

	// THE PUSH IS VERIFIED BY THE REPOSITORY'S OWN SECRET, and confirmed at the
	// forge over the deploy key by the builder that plans it: a commit the branch
	// does not hold is queued, and builds nothing.
	hook := cloud.forge + "/hook/" + linked.ProjectID
	require.Equal(t, http.StatusNotFound, deliver(t, f.Forge, hook, configRepo, "not-the-secret", linked.Pushed).StatusCode)
	require.Equal(t, http.StatusAccepted, deliver(t, f.Forge, hook, configRepo, wire, strings.Repeat("a", 40)).StatusCode)
	require.Eventually(t, func() bool {
		return deliver(t, f.Forge, hook, configRepo, wire, linked.Pushed).StatusCode == http.StatusAccepted
	}, time.Minute, time.Second, "the pushed commit was never confirmed")
	require.Equal(t, http.StatusAccepted, deliver(t, f.Forge, otherForge+"/hook/"+linked.ProjectID, configRepo, wire, linked.Pushed).StatusCode)

	type job struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	// A PUSH IS A PLAN AND A JOB PER ENVIRONMENT IT FEEDS: this project's one, for
	// the pushed commit, both succeeding; and one plan for the commit the branch
	// does not hold, failed where the builder checks it out.
	var jobs []job
	ended := func(want string) (n int, last string) {
		for _, j := range jobs {
			if j.Status == want {
				n, last = n+1, j.ID
			}
		}
		return n, last
	}
	require.Eventually(t, func() bool {
		jobs = nil
		return json.Unmarshal([]byte(ok(t, "jobs", "--profile", "owner", "--dir", dir, "-o", "json")), &jobs) == nil && len(jobs) > 0
	}, time.Minute, time.Second, "the verified push queued a job")
	require.Eventually(t, func() bool {
		jobs = nil
		if json.Unmarshal([]byte(ok(t, "jobs", "--profile", "owner", "--dir", dir, "-o", "json")), &jobs) != nil {
			return false
		}
		succeeded, _ := ended("success")
		failed, _ := ended("failed")
		return len(jobs) == 3 && succeeded == 2 && failed == 1
	}, 3*time.Minute, 2*time.Second, "the build cloned over the deploy key and succeeded: %v", jobs)
	_, refused := ended("failed")
	require.Contains(t, ok(t, "job", "--profile", "owner", "-o", "json", "--", refused), "does not hold",
		"the commit the branch does not hold is refused at the forge, by name")

	// A RELINK KEEPS THE MAIN REPOSITORY BUILDING: the new webhook and deploy
	// key go in beside the earlier ones, which serve until forge proves the new ones
	// on their hook's ping, and are deleted only then.
	relinked := make(chan result, 1)
	go func() {
		relinked <- tau("link", "--profile", "owner", "--dir", dir, "--wait", "3m", configRepo.String(), "-o", "json")
	}()
	var fresh forge.Handle
	require.Eventually(t, func() bool {
		for _, h := range installed(t, f.Forge, configRepo) {
			if h.Handle != hooks[0].Handle {
				fresh = h.Handle
			}
		}
		return fresh != ""
	}, time.Minute, 100*time.Millisecond, "the relink installed no webhook beside the earlier one")
	require.Equal(t, http.StatusAccepted, deliver(t, f.Forge, hook, configRepo, wire, linked.Pushed).StatusCode, "the earlier webhook stopped serving while the relink waited")
	require.Eventually(t, func() bool {
		return post(t, f.Forge, hook, configRepo, f.HookWire(fresh), "").StatusCode == http.StatusAccepted
	}, time.Minute, 250*time.Millisecond, "forge never proved the relink")
	answered := <-relinked
	require.Equal(t, 0, answered.code, answered.stderr)
	type relinkAnswer struct {
		config.Link
		Relinking []string `json:"relinking"`
	}
	var relink relinkAnswer
	require.NoError(t, json.Unmarshal([]byte(answered.stdout), &relink))
	require.Empty(t, relink.Relinking, "the relink was proven before link stopped waiting")
	after := installed(t, f.Forge, configRepo)
	require.Len(t, after, 1, "the earlier webhook is deleted once the relink is proven")
	require.Equal(t, fresh, after[0].Handle)
	require.Equal(t, http.StatusAccepted, deliver(t, f.Forge, hook, configRepo, f.HookWire(fresh), linked.Pushed).StatusCode)
	require.Equal(t, http.StatusAccepted, deliver(t, f.Forge, hook, configRepo, wire, linked.Pushed).StatusCode, "a delivery the earlier webhook signed is honoured for the grace")

	// A SECOND TAU USER sees nothing until invited to the project's org, then
	// reads; removed, the project is a 404 again.
	r := tauIn(adminPassword+"\n", append([]string{"login", "--profile", "admin", "--name", "root", "--password-stdin"}, cloud.flags()...)...)
	require.Equal(t, 0, r.code, r.stderr)
	type createdUser struct {
		ID string `json:"id"`
	}
	var bob createdUser
	r = tauIn("bobs-password-1\n", "users", "create", "bob", "--profile", "admin", "--login", "--password-stdin", "-o", "json")
	require.Equal(t, 0, r.code, r.stderr)
	require.NoError(t, json.Unmarshal([]byte(r.stdout), &bob))
	r = tauIn("bobs-password-1\n", append([]string{"login", "--profile", "bob", "--name", "bob", "--password-stdin"}, cloud.flags()...)...)
	require.Equal(t, 0, r.code, r.stderr)

	// Someone outside the project's org learns nothing of it, and links nothing
	// to it.
	other := t.TempDir()
	require.NoError(t, copyProject(dir, other))
	require.NoError(t, os.RemoveAll(filepath.Join(other, ".git")))
	require.NoError(t, os.Remove(filepath.Join(other, config.LinkFile)))
	r = tau("link", "--profile", "bob", "--dir", other, "--project", linked.ProjectID, f.Keys().Admin.String(), "--manual", "--callback", "https://x.example/hook")
	require.NotZero(t, r.code)
	require.Contains(t, r.stderr, "not found")

	r = tau("jobs", "--profile", "bob", "--project", linked.ProjectID)
	require.Contains(t, r.stderr, "not found")
	require.Equal(t, "[]\n", ok(t, "projects", "--profile", "bob", "-o", "json"))

	type invited struct {
		ID string `json:"id"`
	}
	var invitation invited
	require.NoError(t, json.Unmarshal([]byte(ok(t, "invite", "bob", "--org", "acme", "--role", "viewer", "--profile", "owner", "-o", "json")), &invitation))
	ok(t, "accept", invitation.ID, "--profile", "bob")
	require.Eventually(t, func() bool {
		r := tau("jobs", "--profile", "bob", "--project", linked.ProjectID, "-o", "json")
		return r.code == 0 && strings.Contains(r.stdout, jobs[0].ID)
	}, time.Minute, time.Second, "joining the org never let bob read the jobs")
	require.Contains(t, ok(t, "projects", "--profile", "bob"), "acme/default/shop")
	viewer := tau("secrets", "set", "db-url", "y", "--profile", "bob", "--dir", dir, "--project", linked.ProjectID, "--env", "prod")
	require.NotZero(t, viewer.code)
	require.Contains(t, viewer.stderr, "not found", "a viewer manages no secrets")

	ok(t, "member", "remove", "bob", "--org", "acme", "--profile", "owner")
	require.Eventually(t, func() bool {
		return strings.Contains(tau("jobs", "--profile", "bob", "--project", linked.ProjectID).stderr, "not found")
	}, time.Minute, time.Second, "removed from the org, bob still got in")

	// Secrets, owner only.
	require.Eventually(t, func() bool {
		return tau("secrets", "set", "db-url", "postgres://x", "--profile", "owner", "--dir", dir, "--env", "prod").code == 0
	}, time.Minute, time.Second)
	require.Contains(t, ok(t, "secrets", "list", "--profile", "owner", "--dir", dir, "--env", "prod"), "db-url")
	ok(t, "secrets", "unset", "db-url", "--profile", "owner", "--dir", dir, "--env", "prod", "--yes")
	require.Contains(t, ok(t, "status", "--profile", "owner", "--dir", dir), linked.ProjectID)

	t.Setenv(config.EnvToken, f.BadTokenString())
	r = tau("jobs", "--dir", dir)
	require.NotZero(t, r.code)
	require.Contains(t, r.stderr, "unauthorized")
}

// deliver posts a push for repo to hook, signed the way a hub-sha256 forge
// signs: an HMAC of the body keyed with the wire secret it was given.
func deliver(t *testing.T, f *fake.Forge, hook string, repo repokey.Key, wire, commit string) *http.Response {
	t.Helper()
	return post(t, f, hook, repo, wire, commit)
}

// post is a push of commit to repo's main branch delivered to hook, or the ping a
// new hook is sent when commit is empty. The fake builds the payload; it is signed
// again with the installed wire.
func post(t *testing.T, f *fake.Forge, hook string, repo repokey.Key, wire, commit string) *http.Response {
	t.Helper()
	scratch, err := forge.NewSecret()
	require.NoError(t, err)
	at := forge.Hook{Key: repo, Scheme: forge.SchemeHubSHA256, Secret: scratch}
	d, err := f.NonPushDelivery(at)
	if commit != "" {
		d, err = f.Delivery(at, "refs/heads/main", commit)
	}
	require.NoError(t, err)
	mac := hmac.New(sha256.New, []byte(wire))
	mac.Write(d.Body)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, hook, bytes.NewReader(d.Body))
	require.NoError(t, err)
	req.Header = d.Header.Clone()
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp
}

// installed is the hooks the fake forge holds on repo.
func installed(t *testing.T, f *fake.Forge, repo repokey.Key) []forge.InstalledPushHook {
	t.Helper()
	s, err := forges.For(repo, f.Token())
	require.NoError(t, err)
	hooks, err := s.ListPushHooks(t.Context(), repo)
	require.NoError(t, err)
	return hooks
}

// copyProject copies a project's documents, so a second directory carries
// the same project.yaml id.
func copyProject(from, to string) error {
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), data, 0o644)
	})
}

func basic(user, token string) string {
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
}

// made makes the project name on the cloud the CLI is signed in to, in the
// signed-in user's own org, binds dir to it, and is its id.
func made(t *testing.T, dir, name string) string {
	t.Helper()
	until(t, "project", func() result { return tau("project", "create", name, "--dir", dir) })
	return boundTo(t, dir)
}

// boundTo is the id of the project dir is bound to.
func boundTo(t *testing.T, dir string) string {
	t.Helper()
	l, err := config.ReadLink(dir)
	require.NoError(t, err)
	return l.ProjectID
}

func deployKeyPair(t *testing.T) (private, public string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(priv, "tau console")
	require.NoError(t, err)
	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(block)), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

// admin is c's auth section with root its admin.
func admin(t *testing.T, c instance.Config) auth.Config {
	t.Helper()
	a, err := instance.SectionAs[auth.Config](c, service.Auth)
	require.NoError(t, err)
	a.Admin = auth.Admin{Name: "root"}
	return a
}
