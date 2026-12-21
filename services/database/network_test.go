package database

import (
	"slices"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/rendezvous"
	dbclient "github.com/taubyte/tau/services/database/client"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// finds connects every database node of nodes to every other and waits until each
// one's discovery finds the rest.
func finds(t *testing.T, mn *peer.Mocknet, nodes []*server) {
	t.Helper()
	for i, a := range nodes {
		for _, b := range nodes[i+1:] {
			servicetest.Meet(t, mn, a.node, b.node, dbclient.Protocol)
			servicetest.Finds(t, b.node, dbclient.Protocol, a.node.ID())
		}
	}
}

// gone is a database node s found that has since gone, which its discovery still
// names. With above, it is a node placement ranks above s for that address.
func gone(t *testing.T, mn *peer.Mocknet, s *server, above ...address) libp2ppeer.ID {
	t.Helper()
	for {
		p := mn.Mock(t.Context())
		if len(above) > 0 && !outranks(above[0], p.ID(), s) {
			p.Close()
			continue
		}
		servicetest.Gone(t, mn, s.node, p, dbclient.Protocol)
		return p.ID()
	}
}

// outranks is whether placement ranks id above s for at.
func outranks(at address, id libp2ppeer.ID, s *server) bool {
	ranked := rendezvous.Rank(resourceOf(at), []rendezvous.Peer{{ID: s.peer, Accepts: true}, {ID: id.String(), Accepts: true}})
	return ranked[0].ID == id.String()
}

// registered is a manifests node on mn holding the fixture's deployment, published
// through manifests' client as a build publishes one.
func registered(t *testing.T, mn *peer.Mocknet) peer.Node {
	t.Helper()
	m := newMachine(t, mn)
	m.beside("", groupsOn{node: m.Node, root: m.root})
	reg, err := manifestsService.New(as{machine: m, name: manifests.Descriptor.Name})
	require.NoError(t, err)
	m.start(t, manifests.Descriptor.Name, reg)

	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	client, err := manifests.New(caller).At(m.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	require.Eventually(t, func() bool {
		_, err := client.Publish(t.Context(), manifests.Publication{Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled(t)})
		return err == nil
	}, 10*time.Second, 20*time.Millisecond, "manifests never took the fixture")
	return m.Node
}

// databaseOn is a database node on mn that has found the register at reg, built
// from opts, not yet serving. A nil reg is a node that found none.
func databaseOn(t *testing.T, mn *peer.Mocknet, reg peer.Node, opts ...option) (*server, error) {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	if reg != nil {
		servicetest.Meet(t, mn, p, reg, manifests.Protocol)
	}
	m := &machine{Node: p, Served: &service.Served{}, root: t.TempDir(), sections: map[string]func(any) error{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return build(as{machine: m, name: Descriptor.Name}, opts...)
}

// serveOn is databaseOn serving, with the region's floor, closed with the test.
func serveOn(t *testing.T, mn *peer.Mocknet, reg peer.Node, floor int, opts ...option) *server {
	t.Helper()
	s, err := databaseOn(t, mn, reg, opts...)
	require.NoError(t, err)
	s.region = floorOf(floor)
	require.NoError(t, s.serve(t.Context()))
	t.Cleanup(func() { s.Close() })
	return s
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
