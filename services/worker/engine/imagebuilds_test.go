package engine

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// THE IMAGES A HELD DEPLOYMENT RUNS ARE THE BUILDS OF ITS CONTAINER PACKAGES: the
// fixture's worker-pool-code, built from its source. Its four images named by
// reference are no build, and neither is a package of another tier.
func TestTheImageBuildsAreTheHeldDeploymentsContainerPackages(t *testing.T) {
	h := newHarness(t)
	got, err := h.Worker.ImageBuilds(t.Context())
	require.NoError(t, err)
	require.Empty(t, got, "a deployment not held runs nothing here")

	holding(t, h, "function", "checkout")
	got, err = h.Worker.ImageBuilds(t.Context())
	require.NoError(t, err)
	require.Equal(t, []registry.Identity{{Project: "shop", Environment: "prod", Resource: "bffc12a6-7a3e-8a42-84a4-18d5290d68fc"}}, got,
		"at the commit the revision pins for it, which is none")
}

// A HELD DEPLOYMENT THAT CANNOT BE READ IS NO ANSWER, rather than an answer that
// leaves its images out.
func TestImageBuildsOfAnUnreadableDeploymentAreAnError(t *testing.T) {
	h := newHarness(t)
	holding(t, h, "function", "checkout")

	_, err := h.Manifests.Table.Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 2, Compiled: withAPIMemory(t, compiled(t), 123_000_000),
	})
	require.NoError(t, err)
	h.Manifests.breakObjects(true)
	h.clock.advance(time.Second)

	_, err = h.Worker.ImageBuilds(t.Context())
	require.Error(t, err)
}
