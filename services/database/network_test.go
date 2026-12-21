package database

import (
	"slices"
	"sync"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/rendezvous"
	dbclient "github.com/taubyte/tau/services/database/client"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// network is one node's discovery as a test says: what it finds serving each
// protocol.
type network struct {
	mu sync.Mutex
	by map[protocol.ID][]libp2ppeer.ID
}

func (n *network) Find(id protocol.ID) discovery.Resolver {
	n.mu.Lock()
	defer n.mu.Unlock()
	return discovery.Static(n.by[id]...)
}

func (n *network) set(id protocol.ID, ids ...libp2ppeer.ID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.by == nil {
		n.by = map[protocol.ID][]libp2ppeer.ID{}
	}
	n.by[id] = slices.Clone(ids)
}

// finds is every database node of nodes, for each node's discovery to find.
func finds(nodes []*server, nets []*network) {
	ids := make([]libp2ppeer.ID, 0, len(nodes))
	for _, s := range nodes {
		ids = append(ids, s.host.ID())
	}
	for _, n := range nets {
		n.set(dbclient.Protocol, ids...)
	}
}

// registered is a manifests node on mn holding the fixture's deployment, published
// through manifests' client as a build publishes one.
func registered(t *testing.T, mn *peer.Mocknet) libp2ppeer.ID {
	t.Helper()
	m := newMachine(t, mn)
	m.beside("", groupsOn{node: m.Node, root: m.root})
	reg, err := manifestsService.New(as{machine: m, name: manifests.Descriptor.Name})
	require.NoError(t, err)
	m.start(t, manifests.Descriptor.Name, reg)

	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	client, err := manifests.NewClient(caller.Host(), m.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.Eventually(t, func() bool {
		_, err := client.Publish(t.Context(), manifests.Publication{Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled(t)})
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "manifests never took the fixture")
	return m.ID()
}

// databaseOn is a database node on mn reading the register at reg, built from opts,
// not yet serving, and its discovery.
func databaseOn(t *testing.T, mn *peer.Mocknet, reg libp2ppeer.ID, opts ...option) (*server, *network, error) {
	t.Helper()
	net := &network{}
	net.set(manifests.Protocol, reg)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	m := &machine{Node: p, Served: service.NewServed(p.Host(), net), root: t.TempDir(), sections: map[string]func(any) error{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	s, err := build(as{machine: m, name: Descriptor.Name}, opts...)
	return s, net, err
}

// serveOn is databaseOn serving, with the region's floor, closed with the test.
func serveOn(t *testing.T, mn *peer.Mocknet, reg libp2ppeer.ID, floor int, opts ...option) (*server, *network) {
	t.Helper()
	s, net, err := databaseOn(t, mn, reg, opts...)
	require.NoError(t, err)
	s.region = floorOf(floor)
	require.NoError(t, s.serve(t.Context()))
	t.Cleanup(func() { s.Close() })
	return s, net
}

// byRank is nodes ordered as placement ranks them for at, the one it chooses first.
func byRank(at address, nodes []*server) []*server {
	peers := make([]rendezvous.Peer, 0, len(nodes))
	for _, s := range nodes {
		peers = append(peers, rendezvous.Peer{ID: s.peer, Accepts: true})
	}
	out := make([]*server, 0, len(nodes))
	for _, p := range rendezvous.Rank(resourceOf(at), peers) {
		out = append(out, nodes[slices.IndexFunc(nodes, func(s *server) bool { return s.peer == p.ID })])
	}
	return out
}
