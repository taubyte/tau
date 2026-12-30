package peer

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// Faults is a profile's faults, drawn from a seed, for a network whose hosts are not
// a Mocknet's: real hosts a test runs itself. Its streams are planned as a Mocknet
// plans its own, and the network brings its own way of taking two nodes apart.
type Faults struct {
	faulting *faulting
}

// NewFaults is profile's faults drawn from seed: the same seed plans the same faults
// for the same streams.
func NewFaults(profile Profile, seed uint64) *Faults {
	return &Faults{faulting: newFaulting(profile, seed)}
}

// Made names id in the draws by its place among the nodes made on the network, so a
// run that makes its nodes in the same order draws the same way.
func (f *Faults) Made(id peer.ID) {
	f.faulting.made(id)
}

// Open is a stream h opens to p on pids, planned before it opens. A cut it draws is
// made through by, and a pair by holds apart opens nothing.
func (f *Faults) Open(ctx context.Context, h host.Host, p peer.ID, pids []protocol.ID, by Partition) (network.Stream, error) {
	return f.faulting.open(ctx, h, p, pids, by)
}

// Accepted is a stream a peer opened, as the faults hand it on.
func (f *Faults) Accepted(s network.Stream) network.Stream {
	return f.faulting.accepted(s, s.Protocol())
}

// A Partition is how a network takes two of its nodes apart for a span, and whether
// two are apart now.
type Partition interface {
	Cut(a, b peer.ID, d time.Duration) error
	IsCut(a, b peer.ID) bool
}
