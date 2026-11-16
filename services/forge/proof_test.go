package forge

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/taubyte/tau/pkg/git/gittest"
	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/forge/client"
	"github.com/taubyte/tau/services/forge/client/fake"
)

// pending is testProject's hook as auth answers it while forge has yet to prove its
// link.
func pending(h *harness) {
	h.hooks.get = func(project string) (Hook, error) {
		if project != testProject {
			return Hook{}, ErrNoHook
		}
		proven := h.links.Proven(testProject, testRepoKey)
		return Hook{Project: project, Repositories: []HookRepository{{Key: testRepoKey, Proven: proven, Secret: []byte(testSecret)}}}, nil
	}
}

// A LINK IS PROVEN BY ITS HOOK'S PING AND A READ WITH ITS DEPLOY KEY, and the hook
// is asked again, so the next delivery reads it proven and reads nothing.
func TestAPingProvesAPendingLink(t *testing.T) {
	h := newHarness(t, Config{})
	pending(h)

	w := h.do(t, webhookRequest(ping()))

	require.Equal(t, http.StatusAccepted, w.Code)
	require.Equal(t, "not a push event", w.Header().Get("X-Build-Ignored"))
	require.True(t, h.links.Proven(testProject, testRepoKey))
	require.Equal(t, []string{testRepoKey + " " + testKey}, h.reader.reads())
	require.Empty(t, h.queue.enqueues())

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	require.Equal(t, 2, h.hooks.count(), "the proven link was read again")
	require.Len(t, h.reader.reads(), 1, "and a proven link is not read")
	require.Len(t, h.queue.enqueues(), 1)
}

// THE FIRST PUSH PROVES A LINK WHOSE PING WAS MISSED, and is then handed to plm.
func TestThePushOfALinkWhosePingWasMissedProvesIt(t *testing.T) {
	h := newHarness(t, Config{})
	pending(h)

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	require.True(t, h.links.Proven(testProject, testRepoKey))
	require.Equal(t, []enqueued{{testRepoKey, "refs/heads/main", testSHA}}, h.queue.enqueues())
}

func TestALinkIsNotProvenByWhatItsHookDidNotSign(t *testing.T) {
	h := newHarness(t, Config{})
	pending(h)

	require.Equal(t, http.StatusNotFound, h.do(t, webhookRequest(webhookOpts{signature: "forged", body: pushBody("", "")})).Code)
	require.False(t, h.links.Proven(testProject, testRepoKey))
	require.Empty(t, h.reader.reads(), "nothing is read for a delivery that proved nothing")
}

func TestALinkWhoseDeployKeyDoesNotReadIsNotProven(t *testing.T) {
	type testCase struct {
		name    string
		arrange func(*harness)
		status  int
	}
	for _, tc := range []testCase{
		{"the key reads nothing", func(h *harness) { h.reader.err = errors.New("ssh: unable to authenticate") }, http.StatusConflict},
		{"no key kept", func(h *harness) {
			h.links.Keep(testProject, testRepoKey, &authv1.LinkCredentials{HookSecret: []byte(testSecret)})
		}, http.StatusConflict},
		{"unlinked since", func(h *harness) {
			h.links.Fail(connect.NewError(connect.CodeNotFound, orgs.ErrNotFound))
		}, http.StatusNotFound},
		{"auth out of reach", func(h *harness) { h.links.Fail(connect.NewError(connect.CodeUnavailable, errDown)) }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.hooks.get = func(project string) (Hook, error) {
				return Hook{Project: project, Repositories: []HookRepository{{Key: testRepoKey, Secret: []byte(testSecret)}}}, nil
			}
			tc.arrange(h)

			w := h.do(t, webhookRequest(webhookOpts{}))

			require.Equal(t, tc.status, w.Code, bodyOf(t, w))
			require.False(t, h.links.Proven(testProject, testRepoKey))
			require.Empty(t, h.queue.enqueues(), "a pending link builds nothing")
		})
	}
}

// proveRefused is links whose proving write auth refuses.
type proveRefused struct {
	*harness
	err error
}

func (p proveRefused) Prove(context.Context, string, string) error { return p.err }

func (p proveRefused) Linked(ctx context.Context, project, repository string) ([]*authv1.RepositoryLink, error) {
	return p.links.Linked(ctx, project, repository)
}

func (p proveRefused) Of(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error) {
	return p.links.Of(ctx, project, repository)
}

func TestAProofAuthDoesNotKeepIsNoProof(t *testing.T) {
	for err, status := range map[error]int{
		connect.NewError(connect.CodeUnavailable, errDown):          http.StatusServiceUnavailable,
		connect.NewError(connect.CodeNotFound, orgs.ErrNotFound):    http.StatusNotFound,
		connect.NewError(connect.CodeInternal, errors.New("broke")): http.StatusServiceUnavailable,
	} {
		h := newHarness(t, Config{})
		pending(h)
		h.door.links = proveRefused{harness: h, err: err}

		require.Equal(t, status, h.do(t, webhookRequest(ping())).Code, err.Error())
		require.Empty(t, h.queue.enqueues())
	}
}

func TestARepositoryNoKeyNamesIsNotRead(t *testing.T) {
	h := newHarness(t, Config{})
	h.hooks.get = func(project string) (Hook, error) {
		return Hook{Project: project, Repositories: []HookRepository{{Key: "not a key", Secret: []byte(testSecret)}}}, nil
	}
	h.links.Pending(testProject, "not a key")
	h.links.Keep(testProject, "not a key", &authv1.LinkCredentials{HookSecret: []byte(testSecret), DeployKey: testKey})

	require.Equal(t, http.StatusInternalServerError, h.do(t, webhookRequest(ping())).Code)
	require.Empty(t, h.reader.reads())
}

// THE DEPLOY KEY READS THE REPOSITORY OVER SSH, from a host presenting the key
// pinned for it, at the address the git host gives.
func TestADeployKeyReadsTheRepositoryItWasInstalledOn(t *testing.T) {
	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	registry, err := f.Registry(client.Policy{AllowInsecureCallback: true})
	require.NoError(t, err)
	hostKey, _, _, _, err := gossh.ParseAuthorizedKey([]byte(f.HostKey()))
	require.NoError(t, err)

	repo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop"}
	s, err := registry.For(repo, f.Token())
	require.NoError(t, err)
	_, err = s.Create(t.Context(), repo, client.CreateOptions{Private: true})
	require.NoError(t, err)
	priv, pub := gittest.KeyPair(t)
	_, err = s.InstallDeployKey(t.Context(), repo, "tau", strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pub))))
	require.NoError(t, err)

	reads := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{f.Host(): {hostKey}}}
	require.NoError(t, reads.Read(t.Context(), repo, priv), "an empty repository answers the key it was given")

	other, _ := gittest.KeyPair(t)
	require.Error(t, reads.Read(t.Context(), repo, other), "a key the repository was not given reads nothing")

	unpinned := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{}}
	require.ErrorContains(t, unpinned.Read(t.Context(), repo, priv), "no ssh host key is pinned")

	_, wrong := gittest.KeyPair(t)
	mispinned := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{f.Host(): {wrong}}}
	require.Error(t, mispinned.Read(t.Context(), repo, priv), "a host presenting another key is not read")

	elsewhere := repokey.Key{Host: "code.example.com", Owner: "acme", Name: "shop"}
	nowhere := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{elsewhere.Host: {hostKey}}}
	require.Error(t, nowhere.Read(t.Context(), elsewhere, priv), "a host no forge serves is read by none")
}
