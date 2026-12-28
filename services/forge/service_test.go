package forge

import (
	"crypto/tls"
	"net"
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
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/git/gittest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/rendezvous"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/placement/placementtest"
)

// lone is an instance on mn alone, as forge is made on it, its section written as
// section.
func lone(t *testing.T, mn *peer.Mocknet, section map[string]any) service.Host {
	t.Helper()
	in := servicetest.New(t, mn)
	in.Configure(Descriptor.Name, func(into any) error {
		raw, err := yaml.Marshal(section)
		if err != nil {
			return err
		}
		return yaml.Unmarshal(raw, into)
	})
	return in.For(t, Descriptor.Name)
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

	// IT IS FOUND BY ITS PROTOCOL by the other tau nodes.
	require.Contains(t, n.Peer().Host().Mux().Protocols(), Protocol)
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

// Its name is answered from placement, so forge reports its door there once it
// listens.
func TestForgeReportsItsDoorToPlacement(t *testing.T) {
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	p := placementtest.Serve(t, at)
	in := servicetest.New(t, mn, at)
	in.Configure(Descriptor.Name, func(any) error { return nil })
	s, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))

	require.Eventually(t, func() bool { return len(p.Updates(Descriptor.Name)) > 0 }, 10*time.Second, 20*time.Millisecond)
	require.Equal(t, 1.0, p.Updates(Descriptor.Name)[0].GetRoom())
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
	h := newHarnessOver(t, Config{}, links)
	hooks := h.parts.hooks
	ctx := t.Context()
	hookOf := func(project string) (Hook, error) {
		return rpctest.Again(t, func() (Hook, error) { return hooks.Hook(ctx, project) })
	}

	_, err := hookOf(testProject)
	require.ErrorIs(t, err, ErrNoHook, "linked with no secret kept is not a hook")
	_, err = hookOf("nobody")
	require.ErrorIs(t, err, ErrNoHook)

	at := time.Unix(1700000000, 0)
	links.KeepHookSecret(testProject, "github.com/acme/config", &authv1.LinkHookSecret{Secret: []byte("cfg")})
	links.KeepHookSecret(testProject, "github.com/acme/code", &authv1.LinkHookSecret{Secret: []byte("new"), Previous: []byte("old"), ReplacedAt: at.UnixNano()})
	links.KeepHookSecret(testProject, "github.com/acme/none", &authv1.LinkHookSecret{})
	links.KeepDeployKey(testProject, "github.com/acme/none", testKey)
	hook, err := hookOf(testProject)
	require.NoError(t, err)
	require.Equal(t, Hook{Project: testProject, Repositories: []HookRepository{
		{Key: "github.com/acme/config", Proven: true, Secret: []byte("cfg")},
		{Key: "github.com/acme/code", Secret: []byte("new"), Previous: []byte("old"), Replaced: at},
	}}, hook)

	links.FailOn(authmock.AskHookSecret, authDown)
	_, err = hooks.Hook(ctx, testProject)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NotErrorIs(t, err, ErrNoHook, "an unreachable auth is not an answer")
	links.FailOn(authmock.AskHookSecret, nil)

	links.Fail(authDown)
	_, err = hooks.Hook(ctx, testProject)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestProvenIsEachProvenRepositoryOnce(t *testing.T) {
	links := authmock.NewLinks()
	links.Link("p1", "github.com/acme/a", "github.com/acme/b")
	links.Link("p2", "github.com/acme/a")
	links.Pending("p3", "github.com/acme/c")
	h := newHarnessOver(t, Config{}, links)
	got, err := rpctest.Again(t, func() ([]string, error) { return proven(t.Context(), h.parts.links) })
	require.NoError(t, err)
	require.Equal(t, []string{"github.com/acme/a", "github.com/acme/b"}, got)

	links.Fail(authDown)
	_, err = proven(t.Context(), h.parts.links)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestTheForgeNodesAreThisOneAndWhoDiscoveryFinds(t *testing.T) {
	h := newHarness(t, Config{})
	self := h.in.ID().String()
	require.Equal(t, self, h.door.network.Self())
	require.Equal(t, []rendezvous.Peer{{ID: self, Accepts: true}}, h.door.network.Peers(), "a node that has found no other reads every repository")

	h.forgeNode(t)
	peers := h.peers(t, 2)
	require.Equal(t, rendezvous.Peer{ID: self, Accepts: true}, peers[0], "this one first")
	require.True(t, peers[1].Accepts)
}
