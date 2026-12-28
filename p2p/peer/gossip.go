package peer

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// The pause before gossip opens a stream again starts at gossipRetryFirst and
// doubles up to gossipRetryMax.
const (
	gossipRetryFirst = 50 * time.Millisecond
	gossipRetryMax   = 2 * time.Second
)

// gossipHost is the host gossip opens its streams through. Gossip opens its stream
// to a peer once, when identify says the peer speaks gossip, and one that fails to
// open is not opened again while the two stay connected: a single refused stream
// would leave a connected pair without gossip from one to the other, and whatever
// rides on gossip unreplicated, for as long as the connection lasts. Here a stream
// to a peer that speaks the protocol is opened again until it opens, the peer goes,
// or gossip stops.
type gossipHost struct {
	host.Host
}

func (h gossipHost) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	pause := gossipRetryFirst
	for {
		s, err := h.Host.NewStream(ctx, p, pids...)
		if err == nil || !h.worthAgain(ctx, p, pids) {
			return s, err
		}
		t := time.NewTimer(pause)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, err
		}
		pause = min(2*pause, gossipRetryMax)
	}
}

// worthAgain reports whether a stream to p that failed to open is worth opening
// again: gossip still wants it, p is still connected, and identify says p speaks
// one of pids.
func (h gossipHost) worthAgain(ctx context.Context, p peer.ID, pids []protocol.ID) bool {
	if ctx.Err() != nil || h.Network().Connectedness(p) != network.Connected {
		return false
	}
	speaks, err := h.Peerstore().SupportsProtocols(p, pids...)
	return err == nil && len(speaks) > 0
}
