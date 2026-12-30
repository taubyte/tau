package forge

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	gogit "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	githost "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/clients/git/fake"
	"github.com/taubyte/tau/pkg/git"
	"github.com/taubyte/tau/pkg/git/gittest"
	"github.com/taubyte/tau/pkg/git/repokey"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

// pending is testProject's link as auth keeps it while forge has yet to prove it.
func pending(h *harness) {
	h.links.Unlink(testProject, testRepoKey)
	h.links.Pending(testProject, testRepoKey)
}

// A LINK IS PROVEN BY ITS HOOK'S PING AND A READ WITH ITS DEPLOY KEY, and the hook
// is asked again, so the next delivery reads it proven and reads nothing.
func TestAPingProvesAPendingLink(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		pending(h)

		w := h.answer(t, webhookRequest(ping()))

		require.Equal(t, http.StatusAccepted, w.Code)
		require.Equal(t, "not a push event", w.Header().Get("X-Build-Ignored"))
		require.True(t, h.links.Proven(testProject, testRepoKey))
		readOnce(t, h, faulted, testKey)
		require.Empty(t, h.pushed())

		read := len(h.reader.reads())
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		h.lookedUp(t, faulted, 2, "the proven link was read again")
		require.Len(t, h.reader.reads(), read, "and a proven link is not read")
		h.handed(t, faulted, mainPush)
	})
}

// THE FIRST PUSH PROVES A LINK WHOSE PING WAS MISSED, and is then handed to plm.
func TestThePushOfALinkWhosePingWasMissedProvesIt(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		pending(h)

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		require.True(t, h.links.Proven(testProject, testRepoKey))
		h.handed(t, faulted, mainPush)
	})
}

func TestALinkIsNotProvenByWhatItsHookDidNotSign(t *testing.T) {
	h := newHarness(t, Config{})
	pending(h)

	require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "forged", body: pushBody("", "")})).Code)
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
		{"an empty key kept", func(h *harness) { h.links.KeepDeployKey(testProject, testRepoKey, "") }, http.StatusConflict},
		{"its key dropped since the hook was read", func(h *harness) {
			h.links.FailOn(authmock.AskDeployKey, connect.NewError(connect.CodeNotFound, errUnlinked))
		}, http.StatusNotFound},
		{"its key out of reach", func(h *harness) { h.links.FailOn(authmock.AskDeployKey, authDown) }, http.StatusServiceUnavailable},
		{"unlinked since", func(h *harness) {
			h.links.FailOn(authmock.AskProve, connect.NewError(connect.CodeNotFound, errUnlinked))
		}, http.StatusNotFound},
		{"auth out of reach", func(h *harness) { h.links.FailOn(authmock.AskProve, authDown) }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			pending(h)
			tc.arrange(h)

			send := h.answer
			if tc.status == http.StatusServiceUnavailable {
				send = h.do
			}
			w := send(t, webhookRequest(webhookOpts{}))

			require.Equal(t, tc.status, w.Code, bodyOf(t, w))
			require.False(t, h.links.Proven(testProject, testRepoKey))
			require.Empty(t, h.pushed(), "a pending link builds nothing")
		})
	}
}

func TestAProofAuthDoesNotKeepIsNoProof(t *testing.T) {
	for err, status := range map[error]int{
		connect.NewError(connect.CodeUnavailable, errDown):          http.StatusServiceUnavailable,
		connect.NewError(connect.CodeNotFound, errUnlinked):         http.StatusNotFound,
		connect.NewError(connect.CodeInternal, errors.New("broke")): http.StatusServiceUnavailable,
	} {
		h := newHarness(t, Config{})
		pending(h)
		h.links.FailOn(authmock.AskProve, err)

		send := h.answer
		if status == http.StatusServiceUnavailable {
			send = h.do
		}
		require.Equal(t, status, send(t, webhookRequest(ping())).Code, err.Error())
		require.Empty(t, h.pushed())
	}
}

func TestARepositoryNoKeyNamesIsNotRead(t *testing.T) {
	h := newHarness(t, Config{})
	h.links.Unlink(testProject, testRepoKey)
	h.links.Pending(testProject, "not a key")
	keep(h.links, testProject, "not a key", testSecret)

	require.Equal(t, http.StatusInternalServerError, h.answer(t, webhookRequest(ping())).Code)
	require.Empty(t, h.reader.reads())
}

// THE DEPLOY KEY READS THE REPOSITORY OVER SSH, from a host presenting the key
// pinned for it, at the address the git host gives.
func TestADeployKeyReadsTheRepositoryItWasInstalledOn(t *testing.T) {
	f, err := fake.Serve(fake.GitHubLike)
	require.NoError(t, err)
	t.Cleanup(func() { f.Close() })
	registry, err := f.Registry(githost.Policy{AllowInsecureCallback: true})
	require.NoError(t, err)
	hostKey, _, _, _, err := gossh.ParseAuthorizedKey([]byte(f.HostKey()))
	require.NoError(t, err)

	repo := repokey.Key{Host: f.Host(), Owner: fake.Namespace, Name: "shop"}
	s, err := registry.For(repo, f.Token())
	require.NoError(t, err)
	_, err = s.Create(t.Context(), repo, githost.CreateOptions{Private: true})
	require.NoError(t, err)
	priv, pub := gittest.KeyPair(t)
	_, err = s.InstallDeployKey(t.Context(), repo, "tau", strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pub))))
	require.NoError(t, err)

	reads := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{f.Host(): {hostKey}}}
	heads, err := reads.Heads(t.Context(), repo, priv)
	require.NoError(t, err, "an empty repository answers the key it was given")
	require.Empty(t, heads)

	// Once pushed to, its branch heads are what the key reads.
	https, err := s.CloneAddress(repo, githost.HTTPS)
	require.NoError(t, err)
	st, commit := gittest.Repository(t, map[string]string{"README": "hi"})
	local, err := gogit.Open(st, nil)
	require.NoError(t, err)
	_, err = local.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{https.URL}})
	require.NoError(t, err)
	require.NoError(t, local.Push(&gogit.PushOptions{
		RefSpecs: []gitconfig.RefSpec{"refs/heads/main:refs/heads/main", "refs/heads/main:refs/tags/v1"},
		Auth:     &githttp.BasicAuth{Username: https.HTTPUsername, Password: f.TokenString()},
	}))
	heads, err = reads.Heads(t.Context(), repo, priv)
	require.NoError(t, err)
	require.Equal(t, []Push{{Repository: repo.String(), Ref: "refs/heads/main", Commit: commit}}, heads, "branches only: no tag, no HEAD")

	other, _ := gittest.KeyPair(t)
	_, err = reads.Heads(t.Context(), repo, other)
	require.True(t, git.Refused(err), "a key the repository was not given is refused: %v", err)

	unpinned := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{}}
	_, err = unpinned.Heads(t.Context(), repo, priv)
	require.ErrorContains(t, err, "no ssh host key is pinned")

	_, wrong := gittest.KeyPair(t)
	mispinned := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{f.Host(): {wrong}}}
	_, err = mispinned.Heads(t.Context(), repo, priv)
	require.Error(t, err, "a host presenting another key is not read")
	require.False(t, git.Refused(err), "and refused no key")

	elsewhere := repokey.Key{Host: "code.example.com", Owner: "acme", Name: "shop"}
	nowhere := keyReader{forges: registry, pinned: map[string][]gossh.PublicKey{elsewhere.Host: {hostKey}}}
	_, err = nowhere.Heads(t.Context(), elsewhere, priv)
	require.Error(t, err, "a host no forge serves is read by none")
}
