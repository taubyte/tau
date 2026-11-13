package hosted

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/git/gittest"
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
	n := &node{Node: p, Served: service.NewServed(p.ID(), nil, rpc.Retry{For: 50 * time.Millisecond}), root: t.TempDir(), section: section}
	n.running = []service.Running{{Service: groupsOn{node: p, root: n.root}}}
	return n
}

func TestBuildStartsFromItsInstance(t *testing.T) {
	mn := peertest.Net(t)
	s := New()
	require.Nil(t, s.(Service).Public(), "no routes before it starts")
	_, err := s.(Service).Built("shop", "prod", "QmNothing")
	require.ErrorIs(t, err, jobs.ErrNotStarted)
	require.ErrorIs(t, s.(Service).WaitForLeader(t.Context()), jobs.ErrNotStarted)
	require.NoError(t, s.Start(t.Context(), lone(t, mn, map[string]any{"cloudfqdn": "tau.example.io"})))
	t.Cleanup(func() { s.Close() })

	require.NoError(t, s.(Service).WaitForLeader(t.Context()), "it leads its own queue")
	_, err = s.(Service).Built("shop", "prod", "QmNothing")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "and nothing is built")
	_, err = s.(Service).Local().Enqueue(t.Context(), "github.com/acme/app", "refs/heads/main", strings.Repeat("c", 40))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "asked in-process, with no register to say whose the repository is")

	srv := httptest.NewServer(s.(Service).Public())
	t.Cleanup(srv.Close)
	res, err := http.Get(srv.URL + "/cloud")
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusUnauthorized, res.StatusCode, "its routes, which its node's HTTP serves, ask who is calling")

	require.ErrorContains(t, s.Start(t.Context(), lone(t, mn, nil)), "already started")
	require.NoError(t, s.Close())
}

func TestBuildRefusesWhatItCannotServeWith(t *testing.T) {
	gerrit := map[string]any{"host": "review.example.com", "driver": "gerrit", "events": map[string]any{
		"address": "review.example.com:29418", "user": "tau", "key": "not a key"}}
	for name, section := range map[string]map[string]any{
		"a section of the wrong shape": {"maxBodyBytes": []any{"many"}},
		"a namespace that is not one":  {"tenancy": []any{"not a namespace"}},
		"a forge with no driver":       {"forges": []any{map[string]any{"host": "code.example.com", "driver": "fossil"}}},
		"a stream with no pinned key":  {"forges": []any{gerrit}},
		"uploads it cannot keep":       {"uploads": "/dev/null/uploads"},
	} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			s := New()
			require.Error(t, s.Start(t.Context(), lone(t, mn, section)))
			require.NoError(t, s.Close(), "what it opened before refusing closes")
		})
	}
}

func TestAForgeWithAnEventStreamIsFollowed(t *testing.T) {
	mn := peertest.Net(t)
	priv, pub := gittest.KeyPair(t)
	s := New()
	require.NoError(t, s.Start(t.Context(), lone(t, mn, map[string]any{
		"forges": []any{map[string]any{
			"host": "review.example.com", "driver": "gerrit",
			"hostkeys": []any{strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pub)))},
			"events":   map[string]any{"address": "127.0.0.1:1", "user": "tau", "key": priv},
		}},
	})))
	require.NoError(t, s.Close(), "and the stream it opened stops with it")
}

func TestASectionGivenInGoKeepsTheDefaultsItLeavesOut(t *testing.T) {
	raw, err := yaml.Marshal(ingress.Config{MaxBodyBytes: 1 << 20})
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
