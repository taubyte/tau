package database

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/network"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/proto/gen/tau/database/v1/databasev1connect"
	"github.com/taubyte/tau/pkg/rendezvous"
	dbclient "github.com/taubyte/tau/services/database/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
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
	in := servicetest.New(t, mn)
	manifeststest.Serve(t, in).Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled(t)})
	return in.Node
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

// wireTo is the service s as a caller on another node of mn reaches it over the wire.
func wireTo(t *testing.T, mn *peer.Mocknet, s *server) databasev1connect.DatabaseServiceClient {
	t.Helper()
	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	conn, err := rpc.NewClient(caller.Host(), s.host.ID(), dbclient.Protocol)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	return databasev1connect.NewDatabaseServiceClient(conn.HTTP(), conn.URL(), connect.WithInterceptors(resending{t}))
}

// resending sends a unary call again while it answers Unavailable or never reached the
// service, as its caller does.
type resending struct{ t testing.TB }

func (r resending) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		return rpctest.Again(r.t, func() (connect.AnyResponse, error) { return next(ctx, req) })
	}
}

func (resending) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (resending) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// caller is which answers a caller sends again: what its contract says to.
type caller interface {
	sendsAgain(err error) bool
}

// wired is a caller over the wire: Unavailable, or a call that never reached the
// service.
type wired struct{}

func (wired) sendsAgain(err error) bool { return rpctest.SendAgain(err) }

// beside is a caller of the local surface, which answers as the wire does: what the wire
// answers Unavailable. A miss is the tier's own there.
type beside struct{}

func (beside) sendsAgain(err error) bool {
	return err != nil && !errors.Is(err, wasmtier.ErrNotFound) && connect.CodeOf(wire(err)) == connect.CodeUnavailable
}

// again is call, sent again while it answers what c sends again.
func again[T any](t testing.TB, c caller, call func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	rpc.Retry{}.Do(t.Context(), func() error {
		v, err = call()
		if c.sendsAgain(err) {
			return err
		}
		return nil
	})
	return v, err
}

// sent is again for a call that answers only an error.
func sent(t testing.TB, c caller, call func() error) error {
	_, err := again(t, c, func() (bool, error) { return true, call() })
	return err
}

// localOf is s's local surface as a caller beside it calls it.
func localOf(t testing.TB, s *server) wasmtier.KVs { return resent(t, beside{}, s.Local()) }

// resent is kvs as c calls it: each call sent again while it answers what c sends again.
func resent(t testing.TB, c caller, kvs wasmtier.KVs) wasmtier.KVs {
	return resentKVs{t: t, by: c, kvs: kvs}
}

type resentKVs struct {
	t   testing.TB
	by  caller
	kvs wasmtier.KVs
}

func (r resentKVs) OpenKV(ctx context.Context, grant invoke.Grant) (wasmtier.KV, error) {
	kv, err := r.kvs.OpenKV(ctx, grant)
	if err != nil {
		return nil, err
	}
	return resentKV{t: r.t, by: r.by, kv: kv}, nil
}

type resentKV struct {
	t  testing.TB
	by caller
	kv wasmtier.KV
}

func (r resentKV) Get(ctx context.Context, key string) ([]byte, error) {
	return again(r.t, r.by, func() ([]byte, error) { return r.kv.Get(ctx, key) })
}

func (r resentKV) Put(ctx context.Context, key string, value []byte) error {
	return sent(r.t, r.by, func() error { return r.kv.Put(ctx, key, value) })
}

func (r resentKV) Delete(ctx context.Context, key string) error {
	return sent(r.t, r.by, func() error { return r.kv.Delete(ctx, key) })
}

func (r resentKV) Keys(ctx context.Context, prefix string) ([]string, error) {
	return again(r.t, r.by, func() ([]string, error) { return r.kv.Keys(ctx, prefix) })
}

// attempts yields a number for each run of a step whose exact assertion needs the
// network to carry it intact, and fails the test once no run has been in 30 seconds.
// A run a fault touched is still checked, against what holds under faults.
func attempts(t *testing.T) iter.Seq[int] {
	return func(yield func(int) bool) {
		deadline := time.Now().Add(30 * time.Second)
		for run := 0; time.Now().Before(deadline); run++ {
			if !yield(run) {
				return
			}
		}
		t.Fatal("no run of the step was carried intact in 30s")
	}
}

// untilIntact runs a test in a subtest of its own, on a network of its own, until one
// run says it was carried intact: for a step a fault can leave its nodes unfit to run
// again. A subtest's name seeds its network, so each run draws other faults.
func untilIntact(t *testing.T, run func(t *testing.T) (intact bool)) {
	t.Helper()
	for n := range attempts(t) {
		intact := false
		if !t.Run(fmt.Sprintf("run %d", n), func(t *testing.T) { intact = run(t) }) || intact {
			return
		}
	}
}

// faultCount is how many faults a network had made among some nodes and every peer
// they know, when it was read.
type faultCount struct {
	mn     *peer.Mocknet
	nodes  []peer.Node
	before uint64
}

func faultsOf(mn *peer.Mocknet, nodes ...peer.Node) faultCount {
	return faultCount{mn: mn, nodes: nodes, before: faultsAmong(mn, nodes)}
}

// none is whether the network has made no fault among them since.
func (f faultCount) none() bool { return faultsAmong(f.mn, f.nodes) == f.before }

// faultsAmong only grows: what a peerstore knows is never forgotten.
func faultsAmong(mn *peer.Mocknet, nodes []peer.Node) uint64 {
	known := map[libp2ppeer.ID]bool{}
	for _, n := range nodes {
		known[n.ID()] = true
		for _, id := range n.Host().Peerstore().Peers() {
			known[id] = true
		}
	}
	ids := slices.Collect(maps.Keys(known))
	var sum uint64
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			sum += mn.Faulted(a, b)
		}
	}
	return sum
}

// nodesOf is the nodes services run on.
func nodesOf(services ...*server) []peer.Node {
	out := make([]peer.Node, 0, len(services))
	for _, s := range services {
		out = append(out, s.node)
	}
	return out
}

// seeing waits until each of services is connected to its register and to every other,
// and its discovery finds them: the view a step that reads the register and places by
// discovery needs, past a cut that ended before the step began.
func seeing(t *testing.T, services ...*server) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, a := range services {
			for _, b := range services {
				if a != b && !sees(a.node, b.node.ID(), dbclient.Protocol) {
					return false
				}
			}
			if !seesItsRegister(a) {
				return false
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond, "a database node never saw the others and its register again")
}

// seeingAlone is seeing for services that do not look for each other.
func seeingAlone(t *testing.T, services ...*server) {
	t.Helper()
	for _, s := range services {
		seeing(t, s)
	}
}

func seesItsRegister(s *server) bool {
	book := s.node.Host().Peerstore()
	for _, id := range book.Peers() {
		if serves, err := book.SupportsProtocols(id, manifests.Protocol); err == nil && len(serves) > 0 && !sees(s.node, id, manifests.Protocol) {
			return false
		}
	}
	return true
}

func sees(from peer.Node, at libp2ppeer.ID, id protocol.ID) bool {
	return from.Host().Network().Connectedness(at) == network.Connected &&
		slices.Contains(discovery.Find(from, id).Known(), at)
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
