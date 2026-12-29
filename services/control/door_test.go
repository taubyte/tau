package control

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	vault "github.com/taubyte/tau/services/vault/client"
)

func TestOnlyABearerSchemeIsRead(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)
	for _, header := range []string{"", "Basic dXNlcjpwYXNz", "Bearer", "Bearer ", "Bearer   ", "Token x", "bearer " + testToken} {
		req := connect.NewRequest(production)
		if header != "" {
			req.Header().Set("Authorization", header)
		}
		_, err := h.secrets.List(t.Context(), req)
		require.Equal(t, connect.CodeUnauthenticated, codeOf(err), "%q", header)
	}
	require.Empty(t, h.links.RolesAsked(), "nothing unproven reaches auth's roles")
}

func TestATokenAuthRefusesIsUnauthenticated(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)
	_, err := sent(t, h.secrets.List, "not-a-tau-token", production)
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	require.Empty(t, h.links.RolesAsked())
}

// AUTH OUT OF REACH is no answer: nothing is admitted, and nothing says why.
func TestAuthOutOfReachAdmitsNothing(t *testing.T) {
	h := started(t, peertest.Net(t), Config{})
	_, err := h.secrets.List(t.Context(), as(testToken, production))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}

// A call sent again spends what the first spent again, so each call is sent once,
// and what an admitted one answers is exact only on a run the network carried
// intact: a fault answers it Unavailable instead, and the run is made again on a
// fresh node.
func TestOneCredentialIsLimitedAndANodeIsToo(t *testing.T) {
	mn := peertest.Net(t)
	for {
		h := harnessOn(t, mn, Config{CallerRate: Rate{PerMinute: 1, Burst: 2}, NodeRate: Rate{PerMinute: 1, Burst: 3}})
		h.vaulted(t)
		before := h.faults()
		var admitted []connect.Code
		for range 2 {
			_, err := h.secrets.List(t.Context(), as(testToken, production))
			admitted = append(admitted, codeOf(err))
		}
		_, err := h.secrets.List(t.Context(), as(testToken, production))
		require.Equal(t, connect.CodeResourceExhausted, codeOf(err), "the caller's burst is spent")

		_, err = h.secrets.List(t.Context(), as(strangerTok, production))
		admitted = append(admitted, codeOf(err))
		_, err = h.secrets.List(t.Context(), as("tok-fresh", production))
		require.Equal(t, connect.CodeResourceExhausted, codeOf(err), "but the node's burst is spent too")

		want := []connect.Code{0, 0, connect.CodeNotFound}
		if h.faults() == before {
			require.Equal(t, want, admitted, "another credential has a bucket of its own, and the refused call spent none of the node's")
			return
		}
		for i, code := range admitted {
			require.Contains(t, []connect.Code{want[i], connect.CodeUnavailable}, code, "call %d", i)
		}
	}
}

func TestTheConsolesMayCallFromABrowser(t *testing.T) {
	const console = "https://console.example.com"
	h := newHarness(t, Config{Origins: []string{console}})
	h.vaulted(t)

	resp := h.preflight(t, console)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.Equal(t, console, resp.Header.Get("Access-Control-Allow-Origin"))
	require.Equal(t, http.MethodPost, resp.Header.Get("Access-Control-Allow-Methods"))
	require.Contains(t, resp.Header.Get("Access-Control-Allow-Headers"), "Authorization")

	resp = h.preflight(t, "https://elsewhere.example.com")
	require.Empty(t, resp.Header.Get("Access-Control-Allow-Origin"), "another origin's page is refused its answer")

	got, err := rpctest.Again(t, func() (*connect.Response[controlv1.SecretNames], error) {
		req := as(testToken, production)
		req.Header().Set("Origin", console)
		return h.secrets.List(t.Context(), req)
	})
	require.NoError(t, err)
	require.Equal(t, console, got.Header().Get("Access-Control-Allow-Origin"))
}

// forwardCase is a failure of a service control forwards to, and the code control
// answers it with.
type forwardCase struct {
	err  error
	want connect.Code
}

// What a service control forwards to fails with is answered by its code alone.
func TestAForwardedFailureIsItsCodeNeverItsWords(t *testing.T) {
	words := errors.New("node 12D3KooW... said no")
	coded := func(code connect.Code) error { return connect.NewError(code, words) }
	for _, c := range []forwardCase{
		{service.ErrNoneRuns, connect.CodeUnavailable},
		{fmt.Errorf("reach: %w", vault.ErrUnreachable), connect.CodeUnavailable},
		{cm.ErrNoPeers, connect.CodeUnavailable},
		{manifests.ErrNotPublished, connect.CodeNotFound},
		{cm.ErrNotAssigned, connect.CodeNotFound},
		{cm.ErrBadClaim, connect.CodeInvalidArgument},
		{cm.ErrBadDeployment, connect.CodeInvalidArgument},
		{fmt.Errorf("asking: %w", context.DeadlineExceeded), connect.CodeDeadlineExceeded},
		{fmt.Errorf("asking: %w", context.Canceled), connect.CodeCanceled},
		{coded(connect.CodeNotFound), connect.CodeNotFound},
		{coded(connect.CodePermissionDenied), connect.CodeNotFound},
		{coded(connect.CodeInvalidArgument), connect.CodeInvalidArgument},
		{coded(connect.CodeFailedPrecondition), connect.CodeFailedPrecondition},
		{coded(connect.CodeUnavailable), connect.CodeUnavailable},
		{coded(connect.CodeResourceExhausted), connect.CodeUnavailable},
		{coded(connect.CodeDeadlineExceeded), connect.CodeDeadlineExceeded},
		{coded(connect.CodeCanceled), connect.CodeCanceled},
		{coded(connect.CodeInternal), connect.CodeInternal},
		{coded(connect.CodeDataLoss), connect.CodeInternal},
		{words, connect.CodeInternal},
	} {
		got := forwarded("a test", c.err)
		require.Equal(t, c.want, connect.CodeOf(got), "%v", c.err)
		require.NotContains(t, got.Error(), "12D3KooW")
	}
}

func TestADeploymentCallIsAdmittedAsTheOthersAre(t *testing.T) {
	h := newHarness(t, Config{})
	_, err := h.deployments.List(t.Context(), as("", &controlv1.ProjectRequest{Project: testProject}))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	_, err = sent(t, h.deployments.Get, strangerTok, &controlv1.Scope{Project: testProject, Environment: "prod"})
	require.Equal(t, connect.CodeNotFound, codeOf(err))
}
