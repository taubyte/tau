// Package bridge is taucorder's seat in a cloud's swarm: a light client peer
// that names, for any v2 service, the nodes serving it, and lists the nodes it
// has met.
//
// Everything it knows is libp2p's: identify says which protocols a peer speaks,
// learned from the peer itself, and p2p/discovery finds the peers speaking one.
// The bridge serves nothing, so no node ever routes work to it.
package bridge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	libdisc "github.com/libp2p/go-libp2p/core/discovery"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	pdisc "github.com/taubyte/tau/p2p/discovery"
	p2p "github.com/taubyte/tau/p2p/peer"
)

// tau prefixes every protocol a tau service speaks, since every tau proto package
// carries "tau." (p2p/rpc.Protocol).
const tau = "/tau/"

// PickWait is how long Pick waits, unless told otherwise, for a first peer of a
// protocol nobody has been seen serving yet.
const PickWait = 10 * time.Second

// Option adjusts a Bridge as New makes it.
type Option func(*Bridge)

// WithPickWait bounds Pick's wait for a first peer at d.
func WithPickWait(d time.Duration) Option {
	return func(b *Bridge) { b.pickWait = d }
}

// Bridge is a running seat. It is safe for concurrent use.
type Bridge struct {
	host     host.Host
	routing  libdisc.Discoverer
	pickWait time.Duration

	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	disc map[protocol.ID]*pdisc.Discovery
}

// New starts a bridge on an existing host. routing may be nil, in which case only
// connected peers are candidates.
func New(ctx context.Context, h host.Host, routing libdisc.Discoverer, opts ...Option) (*Bridge, error) {
	if h == nil {
		return nil, errors.New("bridge: no host")
	}
	b := &Bridge{host: h, routing: routing, pickWait: PickWait, disc: map[protocol.ID]*pdisc.Discovery{}}
	for _, opt := range opts {
		opt(b)
	}
	b.ctx, b.cancel = context.WithCancel(ctx)
	return b, nil
}

// Host is the bridge's libp2p host.
func (b *Bridge) Host() host.Host { return b.host }

// Node is a peer as identify describes it: the tau protocols it speaks, and the
// addresses clients reach it at.
type Node struct {
	Peer      peer.ID
	Serving   []protocol.ID
	Addresses []string
}

// seekWant is how many nodes Seek asks discovery for, per protocol, and so how many
// each protocol's discovery keeps: more than a fleet a seat lists at once.
const seekWant = 256

// seekEvery is how often Seek meets the nodes discovery has named since it last did.
const seekEvery = 200 * time.Millisecond

// Seek looks for the nodes serving each of ids until ctx ends, so the seat meets the
// fleet beyond its bootstrap peers: discovery finds them through routing, the seat
// connects to each, and identify says what each speaks. Discovery names a peer
// routing found without dialing it, and a peer never met is one identify never
// described.
func (b *Bridge) Seek(ctx context.Context, ids ...protocol.ID) {
	var wg sync.WaitGroup
	for _, id := range ids {
		d, err := b.discovery(id)
		if err != nil {
			continue
		}
		wg.Go(func() { d.Peers(ctx, seekWant) })
		wg.Go(func() {
			tick := time.NewTicker(seekEvery)
			defer tick.Stop()
			for {
				for _, pid := range d.Known() {
					if b.host.Network().Connectedness(pid) != network.Connected {
						// One that cannot be reached is left out, as it is from the fleet.
						b.host.Connect(ctx, peer.AddrInfo{ID: pid})
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	wg.Wait()
}

// Nodes is every peer the bridge has identified speaking a tau protocol.
func (b *Bridge) Nodes() []Node {
	var out []Node
	for _, pid := range b.host.Peerstore().Peers() {
		if pid == b.host.ID() {
			continue
		}
		spoken, err := b.host.Peerstore().GetProtocols(pid)
		if err != nil {
			continue
		}
		var serving []protocol.ID
		for _, id := range spoken {
			if strings.HasPrefix(string(id), tau) {
				serving = append(serving, id)
			}
		}
		if len(serving) == 0 {
			continue
		}
		slices.Sort(serving)
		out = append(out, Node{Peer: pid, Serving: serving, Addresses: p2p.ClientAddressesOf(b.host, pid)})
	}
	return out
}

func (b *Bridge) discovery(id protocol.ID) (*pdisc.Discovery, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if d, ok := b.disc[id]; ok {
		return d, nil
	}
	opts := []pdisc.Option{pdisc.WithMaxPeers(seekWant)}
	if b.routing != nil {
		opts = append(opts, pdisc.WithRouting(b.routing))
	}
	d, err := pdisc.New(b.ctx, b.host, id, opts...)
	if err != nil {
		return nil, err
	}
	b.disc[id] = d
	return d, nil
}

// Pick names the peers speaking id, in the order discovery knows them. It waits
// up to PickWait, or what WithPickWait set, for a first peer.
func (b *Bridge) Pick(ctx context.Context, id protocol.ID) ([]peer.ID, error) {
	d, err := b.discovery(id)
	if err != nil {
		return nil, err
	}
	known := d.Known()
	if len(known) == 0 {
		wctx, cancel := context.WithTimeout(ctx, b.pickWait)
		defer cancel()
		if _, err := d.Any(wctx); err != nil {
			return nil, err
		}
		known = d.Known()
	}
	return known, nil
}

// Failed passes a connection failure to that protocol's discovery.
func (b *Bridge) Failed(id protocol.ID, pid peer.ID) {
	if d, err := b.discovery(id); err == nil {
		d.Failed(pid)
	}
}

// Speaks is whether the peerstore says pid serves id.
func (b *Bridge) Speaks(pid peer.ID, id protocol.ID) bool {
	ok, err := b.host.Peerstore().SupportsProtocols(pid, id)
	return err == nil && len(ok) > 0
}

// Close drops every discovery. It does not close the host.
func (b *Bridge) Close() {
	b.cancel()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.disc {
		d.Close()
	}
}
