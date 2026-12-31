package peer

import (
	"context"
	"time"

	bsmsg "github.com/ipfs/boxo/bitswap/message"
	bsnetwork "github.com/ipfs/boxo/bitswap/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
)

// Bitswap's client sends a want up to three times, a tenth of a second apart, before
// it gives up on a peer. A reply is sent as many times.
const (
	replyTries   = 3
	replyBackoff = 100 * time.Millisecond
)

// repliesSentAgain is the node's bitswap network, sending a message again when its
// stream fails. Bitswap's server sends a reply carrying blocks once and counts it as
// sent whatever happened to it, so a reply lost to one refused or reset stream left
// the asker waiting for its next rebroadcast of what it wants, half a minute later.
type repliesSentAgain struct {
	bsnetwork.BitSwapNetwork
}

func (n repliesSentAgain) SendMessage(ctx context.Context, p peercore.ID, m bsmsg.BitSwapMessage) error {
	var err error
	for try := 1; ; try++ {
		if err = n.BitSwapNetwork.SendMessage(ctx, p, m); err == nil || try == replyTries {
			return err
		}
		wait := time.NewTimer(replyBackoff)
		select {
		case <-ctx.Done():
			wait.Stop()
			return err
		case <-wait.C:
		}
	}
}
