package worker

import (
	"time"

	"github.com/taubyte/tau/pkg/invoke/container"
	"github.com/taubyte/tau/services/worker/volume"
)

// The directories are services/worker/volume's; the worker reaches its node's directory
// and the storage service, which keeps each volume's checkpoints and the pointer to the
// last one in the volume's own bucket.

// checkpointTick is how often this node asks which volumes are due.
//
// IT IS FINER THAN ANY INTERVAL AN AUTHOR CAN DECLARE, because each volume has
// its own and what a tick decides is which of them have come round. How fine is
// this node's decision rather than the adapter's.
const checkpointTick = 5 * time.Second

// disksOrNil is this node's volume backing, or nil when it has no root to put
// one in. CONSTRUCTION ONLY, like the other backings.
//
// A NIL RETURN IS THE STATEMENT. The tier is then handed volumes that keep nothing,
// and refuses a workload that declares a mount, the only unserved capability that
// would lose data rather than fail.
func (n *Service) disksOrNil() (container.Volumes, error) {
	if n.root == "" {
		return nil, nil
	}
	if n.disks == nil {
		stored := volume.Checkpoints(n.store)
		disks, err := volume.New(n.root, stored, stored, logger)
		if err != nil {
			return nil, err
		}
		n.disks = disks
		n.closers = append(n.closers, disks)
	}
	return n.disks, nil
}
