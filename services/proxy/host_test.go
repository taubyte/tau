package proxy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/services/manifests"
	statsService "github.com/taubyte/tau/services/stats"
	"github.com/taubyte/tau/services/worker/engine"
)

// node is what a proxy starts on: a peer, what runs beside it, and its section.
type node struct {
	peer.Node
	*service.Served
	running []service.Running
	config  func(*hostConfig) error
}

func (n *node) Peer() peer.Node            { return n.Node }
func (n *node) Running() []service.Running { return n.running }
func (*node) Root() string                 { return "" }
func (*node) Cloud() string                { return "proxy-test" }
func (*node) Region() string               { return "" }
func (*node) Now() time.Time               { return time.Now() }
func (n *node) Config(into any) error {
	cfg, ok := into.(*hostConfig)
	if !ok {
		return nil
	}
	cfg.CloudFqdn = "tau.example.io"
	cfg.Sweep = 20 * time.Millisecond
	if n.config == nil {
		return nil
	}
	return n.config(cfg)
}

func newNode(t *testing.T, mn *peer.Mocknet, running ...any) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := &node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond})}
	for _, r := range running {
		switch beside := r.(type) {
		case holding:
			n.Serve(engine.Protocol, beside)
		case published:
			beside.on(t, n)
		default:
			n.running = append(n.running, service.Running{Service: r})
		}
	}
	return n
}

// holding is a worker beside a proxy: the proxies in the projects it has loaded.
type holding struct {
	held []engine.Proxy
}

// published is one compiled project, published to a manifests running on the node,
// which a proxy reads over the network like any other.
type published struct{ compiled []byte }

func (p published) on(t *testing.T, n *node) {
	t.Helper()
	m := manifests.New()
	t.Cleanup(func() { m.Close() })
	require.NoError(t, m.Start(t.Context(), n))
	_, err := m.Local().Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: p.compiled})
	require.NoError(t, err)
}

func (h holding) Proxies(context.Context) []engine.Proxy { return h.held }
func (holding) Descriptor() service.Descriptor           { return service.Descriptor{} }

func (holding) Start(context.Context, service.Host) error { return nil }
func (holding) Close() error                              { return nil }

func TestAProxyStartsFromItsNodeAndServesWhatTheWorkerHolds(t *testing.T) {
	mn := peertest.Net(t)
	held := holding{held: []engine.Proxy{{Project: "shop", Environment: "prod", Name: "pgwire"}}}
	s := New()
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context(), newNode(t, mn, held, published{compiled: compiledBytes(t, servable())})))

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 10*time.Millisecond, "the sweep Start runs binds what the worker holds")
	sock := s.Serving()[0]
	require.True(t, strings.HasSuffix(sock.Host, ".tau.example.io"), "named in the cloud's zone, got %q", sock.Host)

	var snap statsService.Snapshot
	s.Report(&snap)
	require.Equal(t, []string{sock.Host}, snap.Serving, "the name a client resolves first")
	require.Len(t, snap.Sockets, 1)
	require.Equal(t, sock.Port, snap.Sockets[0].Port)

	require.NoError(t, s.Close())
	require.Empty(t, s.Serving(), "closing stops the sweep and lets go of every socket")
	require.NoError(t, s.Close(), "close is idempotent")
}

// A proxy starts with no worker beside it, its projects read from manifests and its
// connections forwarded on placement's advice; it refuses only a section it cannot
// read.
func TestAProxyStartsWithNoWorkerBesideIt(t *testing.T) {
	mn := peertest.Net(t)
	start := func(n *node) error {
		s := New()
		t.Cleanup(func() { s.Close() })
		return s.Start(t.Context(), n)
	}
	require.NoError(t, start(newNode(t, mn)))

	broken := newNode(t, mn)
	broken.config = func(*hostConfig) error { return errors.New("no such key") }
	require.ErrorContains(t, start(broken), "no such key")
}
