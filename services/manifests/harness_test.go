package manifests

import (
	"context"
	"errors"
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"github.com/libp2p/go-libp2p/core/host"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"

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
	}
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
