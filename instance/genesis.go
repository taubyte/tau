package instance

import (
	"context"
	"errors"

	"github.com/taubyte/tau/pkg/genesis"
)

// startTakingGenesis starts the node's services, giving them the genesis.yaml in
// its root on its first boot: the keyring keeps the genesis key, each of the
// cloud's own services the secrets it needs. Once every part held from it is kept,
// the file is removed and the boot recorded, until then it stays, read again by a
// node restarted before. One put there after the first boot is removed unread.
func (n *Instance) startTakingGenesis(ctx, loops context.Context) error {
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
	if taken == nil {
		return genesis.Boot(n.cfg.Root)
	}
	// WHAT A SERVICE TOOK IS KEPT AS THE SERVICES IT NEEDS ANSWER, which may be long
	// after they start: the file stays until every part is.
	n.loops.Go(func() {
		select {
		case <-taken.AllKept():
		case <-loops.Done():
			return
		}
		if err := taken.Remove(); err != nil {
			logger.Errorf("%s", err)
			return
		}
		if err := genesis.Boot(n.cfg.Root); err != nil {
			logger.Errorf("%s", err)
		}
	})
	return nil
}
