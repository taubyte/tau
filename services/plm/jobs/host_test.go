package jobs

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/raft"
)

// testHost is an instance as jobs sees it: a peer, a directory, the services
// beside it, and the section an operator wrote.
type testHost struct {
	peer.Node
	*service.Served
	root    string
	running []service.Running
	section map[string]any
}

func (h *testHost) Peer() peer.Node            { return h.Node }
func (h *testHost) Running() []service.Running { return h.running }
func (h *testHost) Root() string               { return h.root }
func (*testHost) Cloud() string                { return "test" }
func (*testHost) Region() string               { return "" }
func (*testHost) Now() time.Time               { return time.Now() }

func (h *testHost) Config(into any) error {
	raw, err := yaml.Marshal(h.section)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

// hostWithConsensus is a host whose instance opens groups, which jobs cannot start
// without.
func hostWithConsensus(t *testing.T, mn *peer.Mocknet, section map[string]any) *testHost {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	h := &testHost{Node: p, Served: service.NewServed(p.Host(), nil), root: t.TempDir(), section: section}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	h.running = []service.Running{{Service: groupsOn{node: p, root: h.root}}}
	return h
}

// unbuiltProject is a project nothing was ever built for.
const unbuiltProject = "0190f3a4-7c1e-7d2a-9b3c-000000000001"

func TestTheBackendStartsFromItsInstance(t *testing.T) {
	mn := peertest.Net(t)
	h := hostWithConsensus(t, mn, nil)
	b, err := New(h)
	require.NoError(t, err)
	require.ErrorIs(t, b.WaitForLeader(t.Context()), ErrNotStarted)
	require.NoError(t, b.Start(t.Context()))
	t.Cleanup(func() { b.Close() })

	require.NoError(t, b.WaitForLeader(t.Context()))
	_, err = b.Built(unbuiltProject, "prod", "QmNothing")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "leading its queue, nothing built is NotFound")

	require.ErrorContains(t, b.Start(t.Context()), "already started")
	require.NoError(t, b.Close())
}

func TestTheBackendNeedsConsensusBesideIt(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	b, err := New(&testHost{Node: p, root: t.TempDir()})
	require.NoError(t, err)
	require.ErrorIs(t, b.Start(t.Context()), ErrNoConsensus)
	require.NoError(t, b.Close(), "jobs that never started close")
}

func TestTheBackendRefusesASectionOfTheWrongShape(t *testing.T) {
	mn := peertest.Net(t)
	_, err := New(hostWithConsensus(t, mn, map[string]any{"maxQueueDepth": "many"}))
	require.Error(t, err)
	_, err = New(hostWithConsensus(t, mn, map[string]any{"maxQueueDepth": -1}))
	require.ErrorContains(t, err, "maxQueueDepth")
	_, err = New(hostWithConsensus(t, mn, map[string]any{"tenancy": []any{"not a namespace"}}))
	require.Error(t, err)
}

// groupsOn opens real groups on a test's peer, timed so a lone peer elects itself in
// milliseconds: the instance's groups, as a service beside it finds them.
type groupsOn struct {
	node peer.Node
	root string
}

func (g groupsOn) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	return raft.New(g.node, namespace, append(quickRaft.Options(), opts...)...)
}

// quickRaft is raft timed for one process.
var quickRaft = raft.Timing{
	Timeouts: raft.TimeoutConfig{
		HeartbeatTimeout:   50 * time.Millisecond,
		ElectionTimeout:    50 * time.Millisecond,
		CommitTimeout:      25 * time.Millisecond,
		LeaderLeaseTimeout: 25 * time.Millisecond,
		SnapshotInterval:   time.Minute,
		SnapshotThreshold:  1000,
	},
	BootstrapTimeout: 200 * time.Millisecond,
}
