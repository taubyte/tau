package instance

import (
	"context"
	"errors"

	"github.com/taubyte/tau/pkg/genesis"
)

// startTakingGenesis starts the node's services, giving them the genesis.yaml in
// its root on its first boot: the keyring keeps the genesis key, each of the
// cloud's own services the secrets it needs. Once they have, the file is removed
// and nothing on the node holds it any more. One put there after the first boot
// is removed unread.
func (n *Instance) startTakingGenesis(ctx context.Context) error {
	taken, err := genesis.Take(n.cfg.Root)
	if errors.Is(err, genesis.ErrBooted) {
		logger.Warnf("%s", err)
		taken, err = nil, nil
	}
	if err != nil {
		return err
	}
	if taken != nil {
		n.provide("", taken)
		defer n.withdraw(taken)
	}
	if err := n.startServices(ctx); err != nil {
		return err
	}
	if taken != nil {
		if err := taken.Remove(); err != nil {
			return err
		}
	}
	return genesis.Boot(n.cfg.Root)
}
