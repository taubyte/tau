package forge

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/git/gittest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

// node is an instance as forge sees it: a peer, a directory, and the section an
// operator wrote.
type node struct {
	peer.Node
	*service.Served
	root    string
	section map[string]any
}

func (n *node) Peer() peer.Node          { return n.Node }
func (*node) Running() []service.Running { return nil }
func (n *node) Root() string             { return n.root }
func (*node) Cloud() string              { return "test" }
func (*node) Region() string             { return "" }
func (*node) Now() time.Time             { return time.Now() }

func (n *node) Config(into any) error {
	raw, err := yaml.Marshal(n.section)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

// lone is a node running nothing beside forge.
func lone(t *testing.T, mn *peer.Mocknet, section map[string]any) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	return &node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond}), root: t.TempDir(), section: section}
}

func TestForgeStartsFromItsInstance(t *testing.T) {
	mn := peertest.Net(t)
	n := lone(t, mn, nil)
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.Equal(t, Descriptor, s.Descriptor())
	require.NotNil(t, s.(service.Public).Public(), "its routes are made with it")

	require.NoError(t, s.Start(t.Context()))
	require.ErrorContains(t, s.Start(t.Context()), "already started")

	// IT IS FOUND BY ITS PROTOCOL, which dns names forge.tau.<cloud> after.
	require.Contains(t, n.Host().Mux().Protocols(), Protocol)
	local, ok := n.Local(Protocol)
	require.True(t, ok)
	require.Equal(t, s, local)

	// Its door, which its node's HTTP serves: a delivery for a project no auth can
	// say anything about is one this node cannot answer yet.
	srv := httptest.NewServer(s.(service.Public).Public())
	t.Cleanup(srv.Close)
	res, err := http.Post(srv.URL+"/hook/"+testProject, "application/json", strings.NewReader("{}"))
	require.NoError(t, err)
	res.Body.Close()
	require.Equal(t, http.StatusServiceUnavailable, res.StatusCode)

	_, err = s.(service.Public).Certificate(&tls.ClientHelloInfo{ServerName: "forge.tau.test"})
	require.Error(t, err, "a cloud that issues none has no certificate to answer with")

	require.NoError(t, s.Close())
}

func TestForgeRefusesWhatItCannotServeWith(t *testing.T) {
	gerrit := map[string]any{"host": "review.example.com", "driver": "gerrit", "events": map[string]any{
		"address": "review.example.com:29418", "user": "tau", "key": "not a key"}}
	for name, section := range map[string]map[string]any{
		"a section of the wrong shape": {"maxBodyBytes": []any{"many"}},
		"an unusable section":          {"callTimeout": "-1s"},
		"a forge with no driver":       {"forges": []any{map[string]any{"host": "code.example.com", "driver": "fossil"}}},
		"a stream with no pinned key":  {"forges": []any{gerrit}},
		"a host key that is none":      {"forges": []any{map[string]any{"host": "github.com", "driver": "github", "hostkeys": []any{"not a key"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := New(lone(t, peertest.Net(t), section))
			require.Error(t, err)
		})
	}

	// A cloud that issues certificates with no zone to issue them for is refused at
	// the start, by cm's client.
	s, err := New(lone(t, peertest.Net(t), map[string]any{"cm": map[string]any{"certificate": map[string]any{"acme": map[string]any{"enabled": true}}}}))
	require.NoError(t, err)
	require.Error(t, s.Start(t.Context()))
	require.NoError(t, s.Close(), "what it opened before refusing closes")
}

func TestForgeFollowsAGitHostsEventStream(t *testing.T) {
	sshd, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { sshd.Close() })
	dialled := make(chan struct{}, 1)
	go func() {
		conn, err := sshd.Accept()
		if err != nil {
			return
		}
		conn.Close()
		dialled <- struct{}{}
	}()

	mn := peertest.Net(t)
	priv, pub := gittest.KeyPair(t)
	s, err := New(lone(t, mn, map[string]any{
		"forges": []any{map[string]any{
			"host": "review.example.com", "driver": "gerrit",
			"hostkeys": []any{strings.TrimSpace(string(gossh.MarshalAuthorizedKey(pub)))},
			"events":   map[string]any{"address": sshd.Addr().String(), "user": "tau", "key": priv},
		}},
	}))
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	select {
	case <-dialled:
	case <-time.After(10 * time.Second):
		t.Fatal("forge never dialled the git host's event stream")
	}
	require.NoError(t, s.Close(), "and the stream it opened stops with it")
}

// A PROJECT'S HOOK IS EVERY ONE OF ITS LINKS AUTH KEEPS A SECRET FOR, pending ones
// too, each with its own secret and whether it is proven.
func TestAHookIsTheLinksAndTheirSecrets(t *testing.T) {
	links := authmock.NewLinks()
	links.Link(testProject, "github.com/acme/config")
	links.Pending(testProject, "github.com/acme/code", "github.com/acme/none")
	hooks := linkedHooks{links}
	ctx := t.Context()

	_, err := hooks.Hook(ctx, testProject)
	require.ErrorIs(t, err, ErrNoHook, "linked with no secret kept is not a hook")
	_, err = hooks.Hook(ctx, "nobody")
	require.ErrorIs(t, err, ErrNoHook)

	at := time.Unix(1700000000, 0)
	links.Keep(testProject, "github.com/acme/config", &authv1.LinkCredentials{HookSecret: []byte("cfg")})
	links.Keep(testProject, "github.com/acme/code", &authv1.LinkCredentials{HookSecret: []byte("new"), PreviousHookSecret: []byte("old"), ReplacedAt: at.UnixNano()})
	links.Keep(testProject, "github.com/acme/none", &authv1.LinkCredentials{DeployKey: testKey})
	hook, err := hooks.Hook(ctx, testProject)
	require.NoError(t, err)
	require.Equal(t, Hook{Project: testProject, Repositories: []HookRepository{
		{Key: "github.com/acme/config", Proven: true, Secret: []byte("cfg")},
		{Key: "github.com/acme/code", Secret: []byte("new"), Previous: []byte("old"), Replaced: at},
	}}, hook)

	_, err = linkedHooks{unreadable{links}}.Hook(ctx, testProject)
	require.ErrorIs(t, err, errDown)
	require.NotErrorIs(t, err, ErrNoHook, "an unreachable auth is not an answer")

	links.Fail(errDown)
	_, err = hooks.Hook(ctx, testProject)
	require.ErrorIs(t, err, errDown)
}

// unreadable is links whose credentials cannot be read.
type unreadable struct{ *authmock.Links }

func (unreadable) Of(context.Context, string, string) (*authv1.LinkCredentials, error) {
	return nil, errDown
}

func TestProvenIsEachProvenRepositoryOnce(t *testing.T) {
	links := authmock.NewLinks()
	links.Link("p1", "github.com/acme/a", "github.com/acme/b")
	links.Link("p2", "github.com/acme/a")
	links.Pending("p3", "github.com/acme/c")
	got, err := proven(t.Context(), links)
	require.NoError(t, err)
	require.Equal(t, []string{"github.com/acme/a", "github.com/acme/b"}, got)

	links.Fail(errDown)
	_, err = proven(t.Context(), links)
	require.ErrorIs(t, err, errDown)
}

// finds is a p2p discovery that finds the forge nodes named.
type finds []libp2ppeer.ID

func (f finds) Find(protocol.ID) discovery.Resolver { return discovery.Static(f...) }

func TestTheForgeNodesAreThisOneAndWhoDiscoveryFinds(t *testing.T) {
	mn := peertest.Net(t)
	n := lone(t, mn, nil)
	alone := discovered{n}
	require.Equal(t, n.ID().String(), alone.Self())
	require.Equal(t, []rendezvous.Member{{ID: n.ID().String(), Accepts: true}}, alone.Members(), "a node that has found no other reads every repository")

	others := mn.Mock(t.Context())
	t.Cleanup(others.Close)
	n.Served = service.NewServed(n.Host(), finds{others.ID()}, rpc.Retry{For: 50 * time.Millisecond})
	require.Equal(t, []rendezvous.Member{{ID: n.ID().String(), Accepts: true}, {ID: others.ID().String(), Accepts: true}}, discovered{n}.Members())
}
