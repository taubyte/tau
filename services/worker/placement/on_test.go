package placement

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	placements "github.com/taubyte/tau/services/placement"
)

// node is a service's host: a peer and what runs beside it.
type node struct {
	peer.Node
	*service.Served
	running []service.Running
}

func (n *node) Peer() peer.Node            { return n.Node }
func (n *node) Running() []service.Running { return n.running }
func (*node) Config(any) error             { return nil }
func (*node) Root() string                 { return "" }
func (*node) Cloud() string                { return "placement-test" }
func (*node) Region() string               { return "" }
func (*node) Now() time.Time               { return time.Now() }

func onNode(t *testing.T, mn *peer.Mocknet) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	return &node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond})}
}

func TestWorkersAreReachedOnPlacementsAdvice(t *testing.T) {
	mn := peertest.Net(t)
	n := onNode(t, mn)
	w, err := On(n)
	require.NoError(t, err)
	require.IsType(t, &placements.Client{}, w.advisor, "placement's advice")
	require.Equal(t, discovered{n}, w.discovered)
	require.Equal(t, n.ID().String(), w.self)
	require.Nil(t, w.opts.local, "no worker beside it, so every node is reached through a stream")
	require.NoError(t, w.Close())
	_, err = discovered{n}.Found()
	require.Error(t, err, "a node that found no worker found one")
}
