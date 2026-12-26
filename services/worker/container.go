package worker

import (
	"context"

	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/container"
)

// The worker's container tier, built over the daemon this machine declared
// (pkg/containers.Declared).

// containerTier builds the runtime over the daemon c declares, loading an image a
// build made from assets. A function, not a method: config is inert data that
// constructs nothing (config_test.go's census).
func containerTier(c containers.Declared, disks container.Volumes, secrets container.Secrets, assets container.Assets) (invoke.Runtime, error) {
	backend, err := containers.Open(c)
	if err != nil {
		return nil, err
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
	return container.New(container.FromSpec{}, containerNode{Backend: backend, Volumes: disks, Secrets: secrets, Assets: assets}, options...)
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
