package mesh

import (
	"context"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// faults is what a mesh's network does to its peers' streams when the run names a
// fault profile (peertest.FaultsEnv): each peer's host opens and accepts streams
// through them, planned by p2p/peer as a Mocknet plans its own.
//
// They reach every stream a peer's host opens or accepts for what runs on it: tau's
// own protocols, raft's among them. libp2p's own (identify, the DHT, gossip,
// bitswap) run on the host beneath and meet only a cut, which closes their
// connections. Links keep loopback's latency: a profile's Latency is not drawn here.
type faults struct {
	ctx    context.Context
	faults *peer.Faults

	mu sync.Mutex
	// hosts are the peers' own hosts, beneath their faults, by id.
	hosts map[peercore.ID]host.Host
	// apart holds each pair that is cut apart, until it is joined again.
	apart  map[[2]peercore.ID]bool
	joins  []*time.Timer
	closed bool
}

func newFaults(ctx context.Context, f *peer.Faults) *faults {
	return &faults{ctx: ctx, faults: f, hosts: map[peercore.ID]host.Host{}, apart: map[[2]peercore.ID]bool{}}
}

// node is n as the faults have it: its host, and each of its scopes', opens and
// accepts streams under them, and still reaches its own protocols (rpc.Self).
func (f *faults) node(n peer.Node) peer.Node {
	f.faults.Made(n.ID())
	f.mu.Lock()
	f.hosts[n.ID()] = n.Host()
	f.mu.Unlock()
	return faultedNode{Node: n, host: rpc.Self(faultyHost{Host: n.Host(), net: f})}
}

// faultedNode is a peer whose host is under its mesh's faults.
type faultedNode struct {
	peer.Node
	host host.Host
}

func (n faultedNode) Host() host.Host { return n.host }

func (n faultedNode) Scope(name string) (peer.Node, error) {
	s, err := n.Node.Scope(name)
	if err != nil {
		return nil, err
	}
	return faultedNode{Node: s, host: n.host}, nil
}

// faultyHost is a peer's host under its mesh's faults: a stream it opens is planned
// before it opens, and one a peer opens is planned as it is handed on.
type faultyHost struct {
	host.Host
	net *faults
}

func (h faultyHost) NewStream(ctx context.Context, p peercore.ID, pids ...protocol.ID) (network.Stream, error) {
	return h.net.faults.Open(ctx, h.Host, p, pids, h.net)
}

func (h faultyHost) SetStreamHandler(pid protocol.ID, handler network.StreamHandler) {
	h.Host.SetStreamHandler(pid, accepting{faults: h.net.faults, handler: handler}.stream)
}

func (h faultyHost) SetStreamHandlerMatch(pid protocol.ID, match func(protocol.ID) bool, handler network.StreamHandler) {
	h.Host.SetStreamHandlerMatch(pid, match, accepting{faults: h.net.faults, handler: handler}.stream)
}

// accepting hands a handler the streams peers open, as the faults have them.
type accepting struct {
	faults  *peer.Faults
	handler network.StreamHandler
}

func (a accepting) stream(s network.Stream) { a.handler(a.faults.Accepted(s)) }

func pairOf(a, b peercore.ID) [2]peercore.ID {
	if b < a {
		a, b = b, a
	}
	return [2]peercore.ID{a, b}
}

// Cut takes a and b apart for d: their connections close, and neither opens a stream
// to the other through the faults until d ends. A pair already apart, or with a peer
// not on the mesh, is left as it is.
func (f *faults) Cut(a, b peercore.ID, d time.Duration) error {
	pair := pairOf(a, b)
	f.mu.Lock()
	h, aOn := f.hosts[a]
	_, bOn := f.hosts[b]
	cutting := aOn && bOn && !f.apart[pair] && !f.closed
	if cutting {
		f.apart[pair] = true
		f.joins = append(f.joins, time.AfterFunc(d, func() { f.join(a, b) }))
	}
	f.mu.Unlock()
	if !cutting {
		return nil
	}
	return h.Network().ClosePeer(b)
}

func (f *faults) IsCut(a, b peercore.ID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.apart[pairOf(a, b)]
}

// join ends a cut between a and b, and connects them again, as a node's peering
// reconnects its peers.
func (f *faults) join(a, b peercore.ID) {
	f.mu.Lock()
	delete(f.apart, pairOf(a, b))
	ha, hb, closed := f.hosts[a], f.hosts[b], f.closed
	f.mu.Unlock()
	if closed {
		return
	}
	ha.Connect(f.ctx, peercore.AddrInfo{ID: b, Addrs: hb.Addrs()})
}

// stop ends the cuts' timers, as the mesh closes.
func (f *faults) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, t := range f.joins {
		t.Stop()
	}
	f.joins = nil
}
