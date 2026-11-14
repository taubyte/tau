package instance

import (
	"context"

	"github.com/taubyte/tau/pkg/genesis"
)

// startTakingGenesis starts the node's services, giving them the genesis.yaml in
// its root on the boot that finds one: the keyring keeps the genesis key, each of
// the cloud's own services the secrets it needs. Once they have, the file is
// removed and nothing on the node holds it any more.
func (n *Instance) startTakingGenesis(ctx context.Context) error {
	taken, err := genesis.Take(n.cfg.Root)
	if err != nil {
		return err
	}
	if taken == nil {
		return n.startServices(ctx)
	}
	n.provide("", taken)
	defer n.withdraw(taken)
	if err := n.startServices(ctx); err != nil {
		return err
	}
	return taken.Remove()
}
