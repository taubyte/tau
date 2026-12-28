package worker

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke/container"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// sitePackageID is the package a build makes an image of, which the project's
// service runs.
const sitePackageID = "a2eb62fa-4ba0-4dfe-ae22-95dc8019e990"

// runsABuiltImage is a project whose service runs an image a build makes from a
// Dockerfile, and whose other service runs an image named by its reference.
func runsABuiltImage(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml": projectYAML,
		"/package/site.yaml": "id: " + sitePackageID + "\noci: {}\nsource: services/site\n" +
			"build:\n    dockerfile:\n        target: serve\n",
		"/package/image.yaml": "id: " + imagePackageID + "\noci: {}\nsource:\n    image: traefik/whoami\n",
		"/service/site.yaml": "id: 164a9ac4-12f5-48ba-a933-63edda22e1cf\npackage: site\n" +
			"execution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n",
		"/service/whoami.yaml": "id: c346654e-b43a-45be-8e77-3b837b911ac3\npackage: image\n" +
			"execution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n",
	})
}

// daemonImages is a daemon's images by name, swept as a daemon sweeps them: each
// name the reference matches and nothing spares goes. Every image here is old.
type daemonImages struct {
	mu    sync.Mutex
	names []string
}

func (d *daemonImages) Clean(_ context.Context, _ time.Duration, reference string, spare ...string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	var kept []string
	for _, name := range d.names {
		in, err := path.Match(reference, name)
		if err != nil {
			return err
		}
		if !in || slices.Contains(spare, name) {
			kept = append(kept, name)
		}
	}
	d.names = kept
	return nil
}

func (d *daemonImages) images() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.names)
}

// unreachableRegistry is a lookup whose registry nobody reaches.
type unreachableRegistry struct{}

func (unreachableRegistry) Artifact(context.Context, registry.Identity) (string, error) {
	return "", errors.New("no registry reachable")
}

// nothingBuilt is the lookup of a cloud that has built nothing.
type nothingBuilt struct{}

func (nothingBuilt) Artifact(_ context.Context, id registry.Identity) (string, error) {
	return "", fmt.Errorf("%w: %s", ErrNotBuilt, id.Resource)
}

// holdingABuiltImage is a worker over daemon holding the deployment of
// runsABuiltImage, whose site the registry keeps a build of.
func holdingABuiltImage(t *testing.T, daemon *daemonImages) *node {
	t.Helper()
	n, _, _ := makeNode(t, peertest.Net(t), Config{Services: []string{Manifests, Worker}}, prebuilt(), withDaemon(daemon))
	n.Manifests().Publish(t, manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: runsABuiltImage(t),
		Builds: map[string]string{sitePackageID: "c0ffee"},
	})
	require.NoError(t, rpctest.Sent(t, func() error {
		_, _, err := n.At(t.Context(), manifests.Deployment{Project: "shop", Environment: "prod"})
		return err
	}))
	require.NotNil(t, n.sweeper, "a worker over a daemon sweeps it")
	return n
}

// sweep is one sweep of n's images, swept again while the network failed its read of
// what is still run: a sweep that cannot tell removes nothing.
func sweep(t *testing.T, n *node) error {
	t.Helper()
	return rpctest.Sent(t, func() error { return n.sweeper.Sweep(t.Context()) })
}

// A WORKER'S SWEEP REMOVES THE IMAGES OF BUILDS NO DEPLOYMENT IT HOLDS RUNS: the
// image of the build its held deployment runs stays, and so does an image it pulled
// by reference, which is no build.
func TestASweepRemovesTheImagesOfBuildsNoHeldDeploymentRuns(t *testing.T) {
	held := container.Named(container.Image{Ref: "bafy" + sitePackageID, Kept: true})
	old := container.Named(container.Image{Ref: "bafyanoldbuild", Kept: true})
	daemon := &daemonImages{names: []string{held, old, "traefik/whoami:latest"}}
	n := holdingABuiltImage(t, daemon)

	require.NoError(t, sweep(t, n))
	require.Equal(t, []string{held, "traefik/whoami:latest"}, daemon.images())
}

// A BUILD THAT CANNOT BE LOOKED UP IS NO SWEEP AT ALL, since one from part of the
// answer would remove an image still run; a build nothing has made yet has no image
// to spare.
func TestASweepThatCannotTellWhatIsRunRemovesNothing(t *testing.T) {
	held := container.Named(container.Image{Ref: "bafy" + sitePackageID, Kept: true})
	daemon := &daemonImages{names: []string{held, "traefik/whoami:latest"}}
	n := holdingABuiltImage(t, daemon)

	n.lookup = unreachableRegistry{}
	require.ErrorContains(t, sweep(t, n), "no registry reachable")
	require.Equal(t, []string{held, "traefik/whoami:latest"}, daemon.images())

	n.lookup = nothingBuilt{}
	require.NoError(t, sweep(t, n))
	require.Equal(t, []string{"traefik/whoami:latest"}, daemon.images(), "what nothing built is run by nothing")
}
