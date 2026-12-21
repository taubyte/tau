package plm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/plm/ingress"
	"github.com/taubyte/tau/services/plm/jobs"
)

// node is an instance as plm sees it: a peer, a directory, the groups it opens,
// and the section an operator wrote.
type node struct {
	peer.Node
	*service.Served
	root    string
	running []service.Running
	section map[string]any
}

func (n *node) Peer() peer.Node            { return n.Node }
func (n *node) Running() []service.Running { return n.running }
func (n *node) Root() string               { return n.root }
func (*node) Cloud() string                { return "test" }
func (*node) Region() string               { return "" }
func (*node) Now() time.Time               { return time.Now() }

func (n *node) Config(into any) error {
	raw, err := yaml.Marshal(n.section)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

// lone is a node running nothing beside build, its instance opening the group its
// queue is, as a lone build process is.
func lone(t *testing.T, mn *peer.Mocknet, section map[string]any) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := &node{Node: p, Served: service.NewServed(p.Host(), nil), root: t.TempDir(), section: section}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	n.running = []service.Running{{Service: groupsOn{node: p, root: n.root}}}
	return n
}

// unbuiltProject is a project nothing was ever built for.
const unbuiltProject = "0190f3a4-7c1e-7d2a-9b3c-000000000001"

func TestBuildStartsFromItsInstance(t *testing.T) {
	mn := peertest.Net(t)
	s, err := New(lone(t, mn, map[string]any{"cloudfqdn": "tau.example.io"}))
	require.NoError(t, err)
	require.Nil(t, s.(Service).Public(), "no routes before it starts")
	_, err = s.(Service).Built(unbuiltProject, "prod", "QmNothing")
	require.ErrorIs(t, err, jobs.ErrNotStarted)
	require.ErrorIs(t, s.(Service).WaitForLeader(t.Context()), jobs.ErrNotStarted)
	require.NoError(t, s.Start(t.Context()))
	t.Cleanup(func() { s.Close() })

	require.NoError(t, s.(Service).WaitForLeader(t.Context()), "it leads its own queue")
	_, err = s.(Service).Built(unbuiltProject, "prod", "QmNothing")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "and nothing is built")
	_, err = s.(Service).Local().Enqueue(t.Context(), &plmv1.PushEvent{RepositoryKey: "github.com/acme/app", Ref: "refs/heads/main", CommitSha: strings.Repeat("c", 40)})
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "asked in-process, with no register to say whose the repository is")

	srv := httptest.NewServer(s.(Service).Public())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/cloud")
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusUnauthorized, res.StatusCode, "its routes, which its node's HTTP serves, ask who is calling")

	require.ErrorContains(t, s.Start(t.Context()), "already started")
	require.NoError(t, s.Close())
}

func TestBuildRefusesWhatItCannotServeWith(t *testing.T) {
	for name, section := range map[string]map[string]any{
		"a section of the wrong shape": {"callTimeout": []any{"many"}},
		"a namespace that is not one":  {"tenancy": []any{"not a namespace"}},
		"an empty eligible ref":        {"eligibleRefs": []any{""}},
		"uploads it cannot keep":       {"uploads": "/dev/null/uploads"},
	} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			s, err := New(lone(t, mn, section))
			if err != nil {
				return
			}
			require.Error(t, s.Start(t.Context()), "refused by neither New nor Start")
			require.NoError(t, s.Close(), "what it opened before refusing closes")
		})
	}
}

func TestASectionGivenInGoKeepsTheDefaultsItLeavesOut(t *testing.T) {
	raw, err := yaml.Marshal(ingress.Config{CallTimeout: time.Second})
	require.NoError(t, err)
	var cfg config
	require.NoError(t, yaml.Unmarshal(raw, &cfg))
	require.Nil(t, cfg.EligibleRefs, "no refs named is the default refs, not none")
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
