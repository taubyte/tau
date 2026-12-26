package worker

import (
	"context"
	"errors"

	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/containers/gc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/container"
)

// The worker's container tier, built over the daemon this machine declared
// (pkg/containers.Declared).

// containerTier builds the runtime over the daemon c declares, loading an image a
// build made from assets, and is the daemon too, for the sweep of its images. A
// function, not a method: config is inert data that constructs nothing
// (config_test.go's census).
func containerTier(c containers.Declared, disks container.Volumes, secrets container.Secrets, assets container.Assets) (invoke.Runtime, gc.Backend, error) {
	backend, err := containers.Open(c)
	if err != nil {
		return nil, nil, err
	}

	// A NODE WITH NOWHERE TO PUT A DIRECTORY MOUNTS NOTHING, and the tier says
	// so on the workload that declared one rather than starting it with an
	// empty layer. See volume.go.
	if disks == nil {
		disks = noDisks{}
	}
	options := []container.Option{
		// THE ONE THING THIS TIER CANNOT DO IS SAID OUT LOUD. A resource's
		// egress allowlist is not enforceable by an nftables floor, so an
		// operator whose author wrote one is told rather than left to assume
		// it took effect.
		container.WithWarn(func(format string, args ...any) { logger.Warnf(format, args...) }),
	}

	// THE SPEC ALREADY CARRIES THE ARTIFACT. A worker reads the image, the
	// memory limit and the environment off the compiled resource, so there is
	// nothing left for an image resolver to look up — container.FromSpec is
	// that, and the Images seam stays for a registry mirror or a local override.
	tier, err := container.New(container.FromSpec{}, containerNode{Backend: backend, Volumes: disks, Secrets: secrets, Assets: assets}, options...)
	if err != nil {
		return nil, nil, err
	}
	return tier, backend, nil
}

// heldImages is what a sweep of the daemon spares: the image of each build the
// deployments this worker holds run, by the name the container tier loads it as.
// A build nothing has made yet has no image to spare; a build that cannot be
// looked up fails the sweep, which then removes nothing.
type heldImages struct{ node *Service }

func (h heldImages) Spared(ctx context.Context) ([]string, error) {
	builds, err := h.node.worker.ImageBuilds(ctx)
	if err != nil {
		return nil, err
	}
	artifacts := h.node.Artifacts()
	spared := make([]string, 0, len(builds))
	for _, id := range builds {
		artifact, err := artifacts.Artifact(ctx, id)
		if errors.Is(err, ErrNotBuilt) {
			continue
		}
		if err != nil {
			return nil, err
		}
		spared = append(spared, container.Named(container.Image{Ref: artifact, Kept: true}))
	}
	return spared, nil
}

// imageSweep is the collector of the images a build made that daemon holds and no
// deployment this worker holds runs, once they are older than its age.
func (n *Service) imageSweep(daemon gc.Backend) (*gc.Collector, error) {
	return gc.New(daemon, gc.Reference(container.KeptImages), gc.Sparing(heldImages{node: n}))
}

// containerNode is what the container tier reaches on this node: its daemon, the
// directories its disks keep, the vault, and the registry an image a build made
// is read from.
type containerNode struct {
	container.Backend
	container.Volumes
	container.Secrets
	container.Assets
}

// noDisks is the volumes of a node with nowhere to put a directory.
type noDisks struct{}

func (noDisks) Mount(context.Context, invoke.Grant) (string, error) {
	return "", container.ErrNoVolumes
}
