package forge

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	auth "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/plm/plmtest"
)

const (
	relinkSecret = "n3w"
	relinkKey    = "-----BEGIN OPENSSH PRIVATE KEY-----\nrelink\n-----END OPENSSH PRIVATE KEY-----"
	relinkID     = "r1"
)

// relinked is testProject's proven link with a relink waiting for forge's proof.
func relinked(h *harness) {
	h.links.Relink(testProject, testRepoKey, relinkID, []byte(relinkSecret), relinkKey)
}

// waiting is the relink testProject's link waits on, empty when none does.
func waiting(t *testing.T, h *harness) string {
	t.Helper()
	ls, err := h.links.Linked(t.Context(), testProject, testRepoKey)
	require.NoError(t, err)
	require.Len(t, ls, 1)
	return ls[0].GetRelink()
}

// A RELINK IS PROVEN BY ITS NEW HOOK'S PING AND A READ WITH ITS NEW DEPLOY KEY, and
// then serves: the next delivery its hook signs builds, and reads nothing.
func TestAPingOfARelinksHookProvesItAndItsCredentialsServe(t *testing.T) {
	h := newHarness(t, Config{})
	relinked(h)

	w := h.do(t, webhookRequest(webhookOpts{signature: relinkSecret, body: pushBody("", "")}))

	require.Equal(t, http.StatusAccepted, w.Code)
	require.Equal(t, "not a push event", w.Header().Get("X-Build-Ignored"))
	require.Equal(t, []string{testRepoKey + " " + relinkKey}, h.reader.reads())
	require.Empty(t, waiting(t, h), "the relink still waits")
	key, err := h.links.DeployKey(t.Context(), testProject, testRepoKey)
	require.NoError(t, err)
	require.Equal(t, relinkKey, key, "the link serves with its relink's deploy key")
	require.Empty(t, h.pushed())

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{signature: relinkSecret})).Code)
	require.Len(t, h.reader.reads(), 1, "a relink proven is not read again")
	require.Equal(t, []plmtest.Push{{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}}, h.pushed())
	require.Contains(t, h.logs.joined(), "proved the relink of "+testRepoKey)

	// The old hook's deliveries, signed just before, still verify for the grace.
	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
}

// WHILE A RELINK WAITS THE LINK SERVES WITH WHAT IT HAS: the old hook's push builds,
// and nothing is read for it.
func TestALinkServesWithItsCredentialsWhileARelinkWaits(t *testing.T) {
	h := newHarness(t, Config{})
	relinked(h)

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	require.Equal(t, []plmtest.Push{{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}}, h.pushed())
	require.Empty(t, h.reader.reads())
	require.Equal(t, relinkID, waiting(t, h))
}

// A relink's first push, when its ping was missed, proves it and builds.
func TestThePushOfARelinkWhosePingWasMissedProvesIt(t *testing.T) {
	h := newHarness(t, Config{})
	relinked(h)

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{signature: relinkSecret})).Code)
	require.Empty(t, waiting(t, h))
	require.Len(t, h.pushed(), 1)
}

// A hook remembered from before the relink is asked again on the relink's ping, which
// then proves it.
func TestARelinkMadeSinceTheHookWasRememberedIsProven(t *testing.T) {
	h := newHarness(t, Config{})
	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	relinked(h)

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{signature: relinkSecret, body: pushBody("", "")})).Code)
	require.Equal(t, 2, h.lookups())
	require.Empty(t, waiting(t, h))
}

func TestARelinkIsNotProvenByWhatItsHookDidNotSign(t *testing.T) {
	h := newHarness(t, Config{})
	relinked(h)

	require.Equal(t, http.StatusNotFound, h.do(t, webhookRequest(webhookOpts{signature: "forged", body: pushBody("", "")})).Code)
	require.Equal(t, relinkID, waiting(t, h))
	require.Empty(t, h.reader.reads(), "nothing is read for a delivery that proved nothing")
}

// A RELINK THAT CANNOT BE PROVEN LEAVES THE LINK AS IT WAS: its delivery is refused,
// and the old hook's still builds.
func TestARelinkThatCannotBeProvenLeavesTheLinkServing(t *testing.T) {
	type testCase struct {
		name    string
		arrange func(*harness)
		status  int
	}
	for _, tc := range []testCase{
		{"its key reads nothing", func(h *harness) { h.reader.fail(errors.New("ssh: unable to authenticate")) }, http.StatusConflict},
		{"an empty key kept", func(h *harness) { h.links.Relink(testProject, testRepoKey, relinkID, []byte(relinkSecret), "") }, http.StatusConflict},
		{"relinked again since the hook was read", func(h *harness) {
			h.links.FailOn(authmock.AskDeployKey, connect.NewError(connect.CodeNotFound, errUnlinked))
		}, http.StatusNotFound},
		{"auth cannot say its key", func(h *harness) { h.links.FailOn(authmock.AskDeployKey, authDown) }, http.StatusServiceUnavailable},
		{"auth no longer waits on it", func(h *harness) {
			h.links.FailOn(authmock.AskProve, connect.NewError(connect.CodeNotFound, errUnlinked))
		}, http.StatusNotFound},
		{"auth cannot prove it", func(h *harness) { h.links.FailOn(authmock.AskProve, authDown) }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			relinked(h)
			tc.arrange(h)

			require.Equal(t, tc.status, h.do(t, webhookRequest(webhookOpts{signature: relinkSecret, body: pushBody("", "")})).Code)
			require.Equal(t, relinkID, waiting(t, h))
			require.Empty(t, h.pushed())

			h.reader.fail(nil)
			h.links.FailOn(authmock.AskDeployKey, nil)
			h.links.FailOn(authmock.AskProve, nil)
			require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code, "the link stopped serving")
			require.Len(t, h.pushed(), 1)
		})
	}
}

// relinkUnread is auth's links with a relink's hook secret answered by err.
type relinkUnread struct {
	Links
	err error
}

func (r relinkUnread) RelinkHookSecret(context.Context, string, string, string) (*authv1.LinkHookSecret, error) {
	return nil, r.err
}

// A relink's hook secret gone since its link was read leaves the hook as the link
// serves; one auth cannot say is a hook that cannot be said.
func TestAHookCarriesARelinksSecretWhileAuthKeepsIt(t *testing.T) {
	h := newHarness(t, Config{})
	relinked(h)
	ctx := t.Context()

	hook, err := linkedHooks{h.parts.links}.Hook(ctx, testProject)
	require.NoError(t, err)
	require.Equal(t, []byte(relinkSecret), hook.Repositories[0].Relink)
	require.Equal(t, relinkID, hook.relinkOf(testRepoKey))
	require.Empty(t, hook.relinkOf("github.com/acme/other"))

	hook, err = linkedHooks{relinkUnread{h.parts.links, auth.ErrNoCredentials}}.Hook(ctx, testProject)
	require.NoError(t, err)
	require.Empty(t, hook.Repositories[0].Relink)
	require.Equal(t, []byte(testSecret), hook.Repositories[0].Secret)
	require.Empty(t, hook.relinks().Repositories)

	_, err = linkedHooks{relinkUnread{h.parts.links, authDown}}.Hook(ctx, testProject)
	require.ErrorIs(t, err, authDown)
}
