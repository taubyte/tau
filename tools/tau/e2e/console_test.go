//go:build dreaming

package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	forge "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

func TestTheConsolePathAgainstARealFleet(t *testing.T) {
	t.Setenv(config.EnvPath, filepath.Join(t.TempDir(), "config.yaml"))
	t.Setenv(config.EnvToken, "")
	t.Setenv(config.EnvCloud, "")
	gitEnv(t)

	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	cloud, _ := fleet(t, f)

	signUp(t, cloud, f, "")
	path, err := config.Path()
	require.NoError(t, err)
	cfg, err := config.Load(path)
	require.NoError(t, err)
	bearer := cfg.Profiles[cfg.Current].Token
	forgeToken := cfg.Profiles[cfg.Current].Forges[f.Host()].Token
	require.NotEmpty(t, forgeToken)

	call := func(method, route string, body io.Reader) (int, []byte) {
		t.Helper()
		if body == nil {
			body = http.NoBody
		}
		req, err := http.NewRequestWithContext(t.Context(), method, cloud.plm+route, body)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, out
	}

	code, out := call(http.MethodGet, "/cloud", nil)
	require.Equal(t, http.StatusOK, code, string(out))
	type fqdnAnswer struct{ Fqdn string }
	var named fqdnAnswer
	require.NoError(t, json.Unmarshal(out, &named))
	require.Equal(t, e2eCloud, named.Fqdn)

	// At auth, as the user: the project, in their own org, whose id auth issues.
	orgs := authv1connect.NewOrgServiceClient(http.DefaultClient, cloud.auth, codec.Option())
	made, err := orgs.CreateProject(t.Context(), bearing(bearer, &authv1.CreateProjectRequest{Org: "dev", Name: "console-site"}))
	require.NoError(t, err)
	project := made.Msg.GetId()

	// At the forge, as the user: a repository in an organization, pushed.
	repo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "console-site"}
	s, err := forges.For(repo, forge.Token(forgeToken))
	require.NoError(t, err)
	_, err = s.Create(t.Context(), repo, forge.CreateOptions{Private: true})
	require.NoError(t, err)
	work := t.TempDir()
	ok(t, "init", "site", "--dir", work)
	addr, err := s.CloneAddress(repo, forge.HTTPS)
	require.NoError(t, err)
	auth := "Authorization: Basic " + basic(addr.HTTPUsername, forgeToken)
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "-A"}, {"commit", "-q", "-m", "site"}, {"-c", "http.extraHeader=" + auth, "push", "-q", addr.URL, "HEAD:refs/heads/main"}} {
		gitOK(t, work, args...)
	}
	commit := strings.TrimSpace(gitOut(t, work, "rev-parse", "HEAD"))

	// THE LINK, AUTH FIRST: the client hands auth the hook secret and the deploy
	// key's private half, then installs their other halves at the forge (D54).
	secret, err := forge.NewSecret()
	require.NoError(t, err)
	private, public := deployKeyPair(t)
	linked, err := orgs.LinkRepository(t.Context(), bearing(bearer, &authv1.LinkRepositoryRequest{Project: project, Repository: repo.String(), HookSecret: secret.Expose(), DeployKey: private}))
	require.NoError(t, err)
	require.True(t, linked.Msg.GetMain())
	callback, err := url.Parse("https://" + service.Forge + "." + named.Fqdn + "/hook/" + project)
	require.NoError(t, err)
	hook, err := s.RegisterPushHook(t.Context(), repo, callback, secret)
	require.NoError(t, err)
	_, err = s.InstallDeployKey(t.Context(), repo, "tau console", public)
	require.NoError(t, err)

	listed, err := orgs.ListProjects(t.Context(), bearing(bearer, &authv1.ListOrgProjectsRequest{}))
	require.NoError(t, err)
	require.Len(t, listed.Msg.GetProjects(), 1)
	require.Equal(t, project, listed.Msg.GetProjects()[0].GetId())

	// The link's credentials are auth's (D54): a developer's secret written through
	// control is the project's own, and the push below is still checked against the
	// link's secret.
	secrets := controlv1connect.NewSecretServiceClient(http.DefaultClient, cloud.control, codec.Option())
	_, err = secrets.Set(t.Context(), bearing(bearer, &controlv1.SetSecretRequest{Secret: &controlv1.Secret{Project: project, Environment: "prod", Name: "hook"}, Value: []byte("x")}))
	require.NoError(t, err)

	cloud.proven(t, f.Forge, project, repo)
	wire, err := hook.Scheme.Wire(secret)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return deliver(t, f.Forge, cloud.forge+"/hook/"+project, repo, wire, commit).StatusCode == http.StatusAccepted
	}, time.Minute, time.Second, "the push was never confirmed")
	require.Eventually(t, func() bool {
		code, out = call(http.MethodGet, "/jobs/"+project, nil)
		var ids []string
		return code == http.StatusOK && json.Unmarshal(out, &ids) == nil && len(ids) == 1
	}, time.Minute, time.Second, "the push queued no job")

	stranger, err := forge.NewSecret()
	require.NoError(t, err)
	strangerWire, err := hook.Scheme.Wire(stranger)
	require.NoError(t, err)
	require.Equal(t, http.StatusNotFound, deliver(t, f.Forge, cloud.forge+"/hook/"+project, repo, strangerWire, commit).StatusCode)
}

// bearing is a call carrying the tau token, as the console makes it.
func bearing[T any](token string, msg *T) *connect.Request[T] {
	r := connect.NewRequest(msg)
	r.Header().Set("Authorization", "Bearer "+token)
	return r
}

func gitOK(t *testing.T, dir string, args ...string) { gitOut(t, dir, args...) }

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "credential.helper="}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return string(out)
}
