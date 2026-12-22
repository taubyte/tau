package control

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
)

func TestAViewerReadsWhatADeploymentRuns(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{testProject + "/prod": "compiled prod"})
	h.links.Grant(testProject, testUser, authclient.Viewer)

	got, err := h.deployments.Get(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "prod"}))
	require.NoError(t, err)
	require.Equal(t, []byte("compiled prod"), got.Msg.GetCompiled())

	_, err = h.deployments.Get(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "preview"}))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "an environment never published")

	_, err = h.deployments.Get(t.Context(), as(testToken, &controlv1.Scope{Project: otherProject, Environment: "prod"}))
	require.Equal(t, connect.CodeNotFound, codeOf(err))

	listed, err := h.deployments.List(t.Context(), as(testToken, &controlv1.ProjectRequest{Project: testProject}))
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, listed.Msg.GetEnvironments())

	_, err = h.deployments.List(t.Context(), as(testToken, &controlv1.ProjectRequest{Project: otherProject}))
	require.Equal(t, connect.CodeNotFound, codeOf(err))
}

func TestAProjectWithNoDeploymentListsNone(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, nil)
	listed, err := h.deployments.List(t.Context(), as(testToken, &controlv1.ProjectRequest{Project: testProject}))
	require.NoError(t, err)
	require.Empty(t, listed.Msg.GetEnvironments())
}

// NO MANIFESTS ON THE NETWORK is no answer, and never an empty one.
func TestManifestsOutOfReachIsUnavailable(t *testing.T) {
	h := newHarness(t, Config{})
	_, err := h.deployments.List(t.Context(), as(testToken, &controlv1.ProjectRequest{Project: testProject}))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	_, err = h.deployments.Get(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "prod"}))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}

func TestANoneRoleSeesNoDeployment(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{testProject + "/prod": "compiled prod"})
	h.links.Grant(testProject, testUser, authclient.None)
	_, err := h.deployments.Get(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "prod"}))
	require.Equal(t, connect.CodeNotFound, codeOf(err))
}
