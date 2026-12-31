package peer

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	dht "github.com/libp2p/go-libp2p-kad-dht"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	discovery "github.com/libp2p/go-libp2p/p2p/discovery/routing"
	netmock "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/libp2p/go-libp2p/p2p/protocol/identify"
	ma "github.com/multiformats/go-multiaddr"

	helpers "github.com/taubyte/tau/p2p/helpers"
	"github.com/taubyte/tau/p2p/protobook"
	"github.com/taubyte/tau/p2p/rpc"
)

// Mocknet is an in-memory network of mock nodes. Only the nodes made on one can
// reach each other, so a test makes its own.
type Mocknet struct {
	mu  sync.Mutex
	net netmock.Mocknet
	// nodes are the ones LinkAll links until they close; the mocknet itself keeps
	// every peer it ever made.
	nodes map[peer.ID]*node
	// faults is what the network does to what it carries, nil on a reliable one.
	faults *faulting
	// collectEvery is how often each node made on it collects.
	collectEvery time.Duration
}

// NewMocknet is an empty network.
func NewMocknet() *Mocknet {
	return &Mocknet{net: netmock.New(), nodes: map[peer.ID]*node{}, collectEvery: mockCollectEvery}
}

// NewFaultyMocknet is an empty network that injects profile's faults, drawn from
// seed: the same seed plans the same faults for the same streams.
func NewFaultyMocknet(profile Profile, seed uint64) *Mocknet {
	m := NewMocknet()
	m.faults = newFaulting(profile, seed)
	return m
}

// Close takes the network down, with every host on it.
func (m *Mocknet) Close() error {
	if m.faults != nil {
		m.faults.stop()
	}
	return m.net.Close()
}

// host is a mocknet peer keyed like a real node. mocknet's GenPeer signs with
// ECDSA where a node signs with Ed25519, and every pubsub message is signed and then
// checked by its own sender: a mock kvdb spent half of each write on ECDSA.
func (m *Mocknet) host() (host.Host, error) {
	sk, _, err := crypto.GenerateKeyPair(crypto.Ed25519, -1)
	if err != nil {
		return nil, err
	}
	id, err := peer.IDFromPrivateKey(sk)
	if err != nil {
		return nil, err
	}
	// An address in the blackhole range mocknet gives its own peers, unique by the
	// id's tail.
	ip := net.ParseIP("100::")
	suffix := []byte(id)
	if len(suffix) > 8 {
		suffix = suffix[len(suffix)-8:]
	}
	copy(ip[net.IPv6len-len(suffix):], suffix)
	addr, err := ma.NewMultiaddr(fmt.Sprintf("/ip6/%s/tcp/4242", ip))
	if err != nil {
		return nil, err
	}
	h, err := m.net.AddPeer(sk, addr)
	if err != nil {
		return nil, err
	}
	identified, ok := h.(interface{ IDService() identify.IDService })
	if !ok {
		return nil, fmt.Errorf("mock host %T runs no identify", h)
	}
	h.Network().SetStreamHandler(negotiating{h, identified.IDService(), m}.stream)
	if m.faults == nil {
		return h, nil
	}
	m.faults.made(h.ID())
	if len(m.faults.profile.Faults) == 0 {
		return h, nil
	}
	return faulty{Host: h, net: m}, nil
}

// negotiating takes a mock host's inbound streams as a host does, but ends one for
// a protocol it does not serve by closing its side rather than resetting it. A
// mock stream drops a reset's error code and the refusal not yet delivered, so a
// host's refusal would reach its caller as a bare reset, which a call that reached
// its service can end in too; on a real transport the reset's code says it.
// Closing the write side delivers the refusal, and what the caller sent after its
// proposal is read until it closes: a refused read side would fail the caller's
// write before it reads the refusal.
//
// It also has identify track a stream's connection before serving it. A swarm tells
// its notifiees of a connection before it serves the connection's first stream;
// mocknet tells the dialed side on a goroutine of its own while the dialer's
// streams are already served. Identify then answers the dialer on a connection it
// does not track, and pushes what changes next only to the connections it tracks:
// a protocol the dialed side served right after the dial never reached the dialer.
//
// On a network with faults, a stream is handed on as the faults have it.
type negotiating struct {
	host host.Host
	ids  identify.IDService
	net  *Mocknet
}

func (n negotiating) stream(s network.Stream) {
	n.ids.IdentifyWait(s.Conn())
	proto, handle, err := n.host.Mux().Negotiate(s)
	if err != nil {
		s.CloseWrite()
		io.Copy(io.Discard, s)
		s.Close()
		return
	}
	if err := s.SetProtocol(proto); err != nil {
		s.Reset()
		return
	}
	handle(proto, n.net.inboundOf(s, proto))
}

// Mock is a node on m that lives until ctx ends or it is closed.
func (m *Mocknet) Mock(ctx context.Context) Node {
	var (
		err error
		p   node
	)

	p.ctx, p.ctx_cancel = context.WithCancel(ctx)
	p.mocknet = m

	p.host, err = m.host()
	if err != nil {
		panic(err)
	}
	p.self = rpc.Self(p.host)

	p.book, err = protobook.Keep(p.ctx, p.host)
	if err != nil {
		panic(err)
	}

	p.id = p.host.ID()

	p.dht, err = dht.New(p.ctx, p.host)
	if err != nil {
		panic(err)
	}

	repoPath, err := os.MkdirTemp("", "tb-node-*")
	if err != nil {
		panic(err)
	}

	p.ephemeral_repo_path = true

	p.repo_path = fmt.Sprint(repoPath)

	p.store, err = helpers.NewDatastore(p.repo_path)
	if err != nil {
		panic(err)
	}
	p.pins.store = p.store

	p.drouter = discovery.NewRoutingDiscovery(p.dht)

	p.topics = make(map[string]*pubsub.Topic)

	p.messaging, err = pubsub.NewGossipSub(
		p.ctx,
		gossipHost{p.host},
		pubsub.WithFloodPublish(true),
	)
	if err != nil {
		panic(err)
	}

	err = p.dht.Bootstrap(p.ctx)
	if err != nil {
		logger.Warnf("mock DHT bootstrap failed: %v", err)
	}

	m.mu.Lock()
	m.nodes[p.id] = &p
	m.mu.Unlock()

	p.collects(m.collectEvery)
	return &p
}

// LinkAll links each pair of m's open nodes once and unlinks closed ones: the
// mocknet's own LinkAll links every ordered pair of every peer it ever made on
// each call.
func (m *Mocknet) LinkAll() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	open := make([]peer.ID, 0, len(m.nodes))
	for id, n := range m.nodes {
		if n.ctx.Err() == nil {
			open = append(open, id)
			continue
		}
		if err := m.unlinkLocked(id); err != nil {
			return err
		}
	}

	for i, a := range open {
		for _, b := range open[i+1:] {
			if m.faults != nil && m.faults.isCut(a, b) {
				continue
			}
			if err := m.linkLocked(a, b); err != nil {
				return err
			}
		}
	}
	return nil
}

// unlink takes a closing node off m before its host closes. Closing a mock host
// only closes the connections it has: while a link stays, any peer dialing it
// connects again, to a node a real network would refuse.
func (m *Mocknet) unlink(id peer.ID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.unlinkLocked(id)
}

func (m *Mocknet) unlinkLocked(id peer.ID) error {
	delete(m.nodes, id)
	for _, other := range m.net.Peers() {
		for _, l := range m.net.LinksBetweenPeers(id, other) {
			if err := m.net.Unlink(l); err != nil {
				return err
			}
		}
	}
	return nil
}
