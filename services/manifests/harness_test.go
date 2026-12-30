package manifests

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"

	"github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1/manifestsv1connect"
)

// harness is a running Service on one mocknet host, reached from a second one
// over the real transport: connect-go, over go-libp2p-gostream, over libp2p's
// mocknet.
//
// EVERY TEST IN THIS PACKAGE GOES OVER THE WIRE, and that is the point of the
// package. What manifests means is already proven in pkg/manifests against a
// map; what is left to prove here is that a request survives the round trip and
// that a failure arrives as the right status code — neither of which a direct
// handler call would show.
type harness struct {
	Service *server
	Store   Store
	Client  manifestsv1connect.ManifestsServiceClient
	Caller  taupeer.Node
	Server  taupeer.Node
	mn      *taupeer.Mocknet
}

func newHarness(t testing.TB, store Store, opts ...option) *harness {
	t.Helper()

	mn := peertest.Net(t)
	server, caller := mn.Mock(t.Context()), mn.Mock(t.Context())
	t.Cleanup(server.Close)
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())

	s, err := build(server.Host(), append([]option{withStore(store)}, opts...)...)
	require.NoError(t, err)
	require.NoError(t, s.serve(t.Context()))
	t.Cleanup(func() { s.Close() })

	c, err := rpc.NewClient(caller.Host(), server.ID(), client.Protocol)
	require.NoError(t, err)
	t.Cleanup(c.Close)

	return &harness{
		Service: s,
		Store:   store,
		Client:  manifestsv1connect.NewManifestsServiceClient(c.HTTP(), c.URL()),
		Caller:  caller,
		Server:  server,
		mn:      mn,
	}
}

// ask is call's answer to req, sent again while the answer says to send it again.
func ask[Req, Res any](t testing.TB, call func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), req *Req) (*connect.Response[Res], error) {
	t.Helper()
	return rpctest.Again(t, func() (*connect.Response[Res], error) {
		return call(t.Context(), connect.NewRequest(req))
	})
}

// faults is how many faults the network has made between the caller and the
// manifests node. It only grows.
func (h *harness) faults() uint64 { return h.mn.Faulted(h.Caller.ID(), h.Server.ID()) }

// maxRuns bounds untilIntact: a network that faults every run of a step this small is
// broken, not unlucky.
const maxRuns = 20

// untilIntact runs step on a fresh harness over store, each run a subtest of its own
// so the network faults it anew, until a run its network carried intact: no fault
// between the caller and manifests from the harness's making to the step's end, as
// a fault made while the harness was made outlasts it. faulted says whether the
// network has faulted the run so far; a step asserts exactly what an intact run is
// told, and what the contract promises a faulted one.
func untilIntact(t *testing.T, store func() Store, step func(t *testing.T, h *harness, faulted func() bool), opts ...option) {
	t.Helper()
	runs(t, func(t *testing.T) bool {
		h := newHarness(t, store(), opts...)
		faulted := func() bool { return h.faults() > 0 }
		step(t, h, faulted)
		return !faulted()
	})
}

// runs runs step, each run a subtest of its own so the network faults it anew, until
// a run step says the network carried intact.
func runs(t *testing.T, step func(t *testing.T) (intact bool)) {
	t.Helper()
	for run := 1; run <= maxRuns; run++ {
		intact := false
		t.Run(fmt.Sprintf("run %d", run), func(t *testing.T) { intact = step(t) })
		if intact || t.Failed() {
			return
		}
	}
	t.Fatalf("the network faulted each of %d runs", maxRuns)
}

// newClient is the typed client this package vends, at the same manifests node
// as the raw one.
func newClient(t testing.TB, h *harness) *client.Remote {
	t.Helper()
	c, err := client.New(h.Caller).At(h.Server.ID())
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// sending is the typed client, each call sent again while its answer says to, as its
// callers do.
type sending struct {
	t testing.TB
	*client.Remote
}

func newSending(t testing.TB, h *harness) sending { return sending{t: t, Remote: newClient(t, h)} }

func (s sending) Publish(ctx context.Context, p client.Publication) (client.ObjectID, error) {
	return rpctest.Again(s.t, func() (client.ObjectID, error) { return s.Remote.Publish(ctx, p) })
}

func (s sending) Resolve(ctx context.Context, project, environment string) (client.Pointer, error) {
	return rpctest.Again(s.t, func() (client.Pointer, error) { return s.Remote.Resolve(ctx, project, environment) })
}

func (s sending) Object(ctx context.Context, id client.ObjectID) ([]byte, error) {
	return rpctest.Again(s.t, func() ([]byte, error) { return s.Remote.Object(ctx, id) })
}

// owner is a name's deployment, as ResolveHost answers it.
type owner struct{ project, environment string }

func (s sending) ResolveHost(ctx context.Context, fqdn string) (string, string, error) {
	o, err := rpctest.Again(s.t, func() (owner, error) {
		project, environment, err := s.Remote.ResolveHost(ctx, fqdn)
		return owner{project, environment}, err
	})
	return o.project, o.environment, err
}

func (s sending) ResolveView(ctx context.Context, project, environment, destination string) (client.ViewPointer, error) {
	return rpctest.Again(s.t, func() (client.ViewPointer, error) {
		return s.Remote.ResolveView(ctx, project, environment, destination)
	})
}

func (s sending) Assigned(ctx context.Context, destination string) ([]client.Assignment, error) {
	return rpctest.Again(s.t, func() ([]client.Assignment, error) { return s.Remote.Assigned(ctx, destination) })
}

func (s sending) Manifest(ctx context.Context, project, environment string) (client.Manifest, client.ObjectID, error) {
	r, err := rpctest.Again(s.t, func() (client.Revision, error) {
		m, id, err := s.Remote.Manifest(ctx, project, environment)
		return client.Revision{Manifest: m, ID: id}, err
	})
	return r.Manifest, r.ID, err
}

func (s sending) Revisions(ctx context.Context, project, environment string) ([]client.Revision, error) {
	return rpctest.Again(s.t, func() ([]client.Revision, error) { return s.Remote.Revisions(ctx, project, environment) })
}

func newHost(t testing.TB, mn mocknet.Mocknet) host.Host {
	t.Helper()
	h, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	return h
}

// brokenStore reads and writes as a store on the far side of an unreachable
// swarm does: it fails.
type brokenStore struct{ *MemStore }

var errUnreachable = errors.New("the store is unreachable")

func (brokenStore) Get(context.Context, string) ([]byte, bool, error) {
	return nil, false, errUnreachable
}

func (brokenStore) List(context.Context, string) ([]string, error) {
	return nil, errUnreachable
}
