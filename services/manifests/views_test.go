package manifests

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests/client"
)

// node is an instance, running what it is given.
type node struct {
	peer.Node
	*service.Served
}

func (n *node) Peer() peer.Node          { return n.Node }
func (*node) Running() []service.Running { return nil }
func (*node) Config(any) error           { return nil }
func (*node) Root() string               { return "" }
func (*node) Cloud() string              { return "views-test" }
func (*node) Region() string             { return "" }
func (*node) Now() time.Time             { return time.Now() }

var _ service.Host = (*node)(nil)

func mockNode(t testing.TB, mn *peer.Mocknet) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return &node{Node: p, Served: &service.Served{}}
}

// startRegister runs manifests on n, holding one deployment cut in two regions and
// whole for the cloud with none.
func startRegister(t *testing.T, n *node) Service {
	t.Helper()
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	_, err = s.Local().Publish(t.Context(), client.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("whole"), Hosts: []string{"shop.example.com"},
		Views: []client.View{
			{Destination: "region-1", Compiled: []byte("region-1")},
			{Destination: schema.DefaultRegion, Compiled: []byte("default")},
		},
		Builds: map[string]string{"res": "c0ffee"},
	})
	require.NoError(t, err)
	return s
}

func TestViewsReadTheRegisterBesideThemInTheirRegion(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	n := mockNode(t, mn)
	s := startRegister(t, n)

	served, ok := n.Local(client.Protocol)
	require.True(t, ok, "the register did not say its node serves it")
	require.Same(t, s, served)
	v := client.New(n).Views("region-1")
	t.Cleanup(func() { v.Close() })

	p, err := v.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("region-1")), p.Object, "the view placed in its region, not the whole")
	require.Equal(t, map[string]string{"res": "c0ffee"}, p.Builds, "pinning what its built resources run")
	doc, err := v.Object(ctx, p.Object)
	require.NoError(t, err)
	require.Equal(t, "region-1", string(doc))

	project, environment, err := v.ResolveHost(ctx, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, []string{"shop", "prod"}, []string{project, environment})

	whole := client.New(n).Views("")
	t.Cleanup(func() { whole.Close() })
	p, err = whole.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("default")), p.Object, "a cloud with no regions reads the default region's view")
}

func TestViewsReachARegisterElsewhere(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	at, from := mockNode(t, mn), mockNode(t, mn)
	startRegister(t, at)
	servicetest.Meet(t, mn, from, at, client.Protocol)
	v := client.New(from).Views("region-1")

	p, err := rpctest.Again(t, func() (client.Pointer, error) { return v.Resolve(ctx, "shop", "prod") })
	require.NoError(t, err)
	require.Equal(t, client.IDOf([]byte("region-1")), p.Object)
	project, err := hostOf(t, v, "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, "shop", project)
	require.NoError(t, v.Close())
}

func TestViewsWithNoRegisterToReadAreRefusedByName(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	v := client.New(mockNode(t, mn)).Views("")
	t.Cleanup(func() { v.Close() })

	_, err := v.Resolve(ctx, "shop", "prod")
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, err = v.Object(ctx, client.IDOf([]byte("x")))
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, _, err = v.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, service.ErrNoneRuns)
}
