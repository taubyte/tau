package auth

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/auth/projects"
)

// node is what auth starts on: a peer, its root, its clock, the databases it
// shares and the raft groups it opens, what runs beside it, the nodes discovery
// names, and auth's section of the config an operator wrote.
type node struct {
	peer.Node
	*service.Served
	root    string
	now     func() time.Time
	auth    hostConfig
	finds   *finding
	running []service.Running
	// config, when set, is how reading any config goes instead.
	config func(into any) error
}

func (n *node) Peer() peer.Node            { return n.Node }
func (n *node) Running() []service.Running { return n.running }
func (n *node) Root() string               { return n.root }
func (*node) Cloud() string                { return "auth-test" }
func (*node) Region() string               { return "" }
func (n *node) Now() time.Time {
	if n.now != nil {
		return n.now()
	}
	return time.Now()
}
func (n *node) Config(into any) error {
	if n.config != nil {
		return n.config(into)
	}
	if c, ok := into.(*hostConfig); ok {
		*c = n.auth
	}
	return nil
}

// shared is a node's databases: one store for every name, or a fresh one each.
type shared struct {
	db  kvdb.Instance
	err error
}

func (s shared) Database(name string, _ kvdb.Retention) (kvdb.Instance, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.db != nil {
		return s.db, nil
	}
	return kvdbmock.New().New(nil, name, 0)
}

// newNode runs what it is given beside auth, and raft groups of one after them.
func newNode(t *testing.T, mn *peer.Mocknet, running ...any) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	n := &node{Node: p, root: t.TempDir(), finds: &finding{}}
	n.Served = service.NewServed(p.Host(), n.finds)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	for _, r := range append(running, raft.MockGroups{}) {
		n.running = append(n.running, service.Running{Service: r})
	}
	return n
}

func TestAuthStartsFromItsNodeAndServesItsProtocolThere(t *testing.T) {
	mn := peertest.Net(t)
	n := newNode(t, mn, shared{})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))

	served, ok := n.Local(Protocol)
	require.True(t, ok, "auth did not say its node serves its protocol")
	require.Same(t, s, served)
	require.Equal(t, "tau:auth-test", s.cfg.Issuer, "a node naming no issuer issues as its cloud")
	_, ok = s.identity.(*Users)
	require.True(t, ok, "with users kept, auth decides admission from them")
}

func TestTheProjectTableIsAuthsOwnBesideIt(t *testing.T) {
	mn := peertest.Net(t)
	require.Equal(t, Protocol, projects.Protocol, "the table is served on auth's listener")
	n := newNode(t, mn, shared{})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))

	table := projects.On(n)
	t.Cleanup(func() { table.Close() })
	rec, err := table.LinkProject(t.Context(), projects.Link{Project: "QmShop", Config: "github.com/acme/shop", Claimant: "alice"})
	require.NoError(t, err)
	held, err := s.Projects().Project(t.Context(), "QmShop")
	require.NoError(t, err)
	require.Equal(t, rec, held, "the link landed in auth's own table, with no client between")
}

func TestAuthKeepsNoTableUntilItStarts(t *testing.T) {
	s, err := New(newNode(t, peertest.Net(t), shared{}))
	require.NoError(t, err)
	require.Nil(t, s.Projects())
}

func TestAuthTakesTheIdentityItsNodeGivesIt(t *testing.T) {
	mn := peertest.Net(t)
	n := newNode(t, mn, shared{}, AdmitAll{})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	require.Equal(t, AdmitAll{}, s.identity)
}

func TestAuthRefusesWhatItCannotStartWith(t *testing.T) {
	mn := peertest.Net(t)
	require.ErrorContains(t, refusal(t, newNode(t, mn)), "no databases")
	require.ErrorContains(t, refusal(t, newNode(t, mn, shared{err: errors.New("disk gone")})), "disk gone")

	groupless := newNode(t, mn, shared{})
	groupless.running = slices.DeleteFunc(groupless.running, func(r service.Running) bool { _, ok := r.Service.(raft.MockGroups); return ok })
	require.ErrorContains(t, refusal(t, groupless), "no raft groups")
	rootless := newNode(t, mn, shared{})
	rootless.root = ""
	require.ErrorContains(t, refusal(t, rootless), "no root")

	broken := newNode(t, mn, shared{})
	broken.config = func(any) error { return errors.New("no such key") }
	require.ErrorContains(t, refusal(t, broken), "no such key")

	undriven := newNode(t, mn, shared{})
	undriven.config = func(into any) error {
		into.(*hostConfig).Auth = Config{Forges: []ForgeApp{{Host: "code.example.com", ClientID: "c"}}}
		return nil
	}
	require.Error(t, refusal(t, undriven), "a forge app for a forge the cloud does not serve")
}

// refusal is why auth does not run on h: what New or Start refuses, or nil.
func refusal(t *testing.T, h service.Host) error {
	t.Helper()
	s, err := New(h)
	if err != nil {
		return err
	}
	t.Cleanup(func() { s.Close() })
	return s.Start(t.Context())
}
