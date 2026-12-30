package servicetest_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
)

const served protocol.ID = "/servicetest/test/1"

// serve has node answer served until the test ends.
func serve(t *testing.T, node peer.Node) {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), node.Host(), served, http.NotFoundHandler())
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
}

// recorded is a service that only says whether it was started and closed.
type recorded struct{ started, closed atomic.Bool }

func (r *recorded) Descriptor() service.Descriptor { return service.Descriptor{Name: "recorded"} }

func (r *recorded) Start(context.Context) error {
	r.started.Store(true)
	return nil
}

func (r *recorded) Close() error {
	r.closed.Store(true)
	return nil
}

// settings is a service's config section.
type settings struct{ Port int }

// portSection is a section that sets the port.
type portSection int

func (p portSection) decode(into any) error {
	into.(*settings).Port = int(p)
	return nil
}

var errRefused = errors.New("refused")

func refusing(any) error { return errRefused }

func TestAnInstanceIsConnectedToTheOthersItIsMadeWith(t *testing.T) {
	mn := peertest.Net(t)
	a := servicetest.New(t, mn)
	b := servicetest.New(t, mn)
	c := servicetest.New(t, mn, a, b)

	require.Equal(t, network.Connected, c.Host().Network().Connectedness(a.ID()))
	require.Equal(t, network.Connected, c.Host().Network().Connectedness(b.ID()))
	require.Equal(t, rpc.Retry{For: 50 * time.Millisecond}, rpc.RetryOf(c))

	require.DirExists(t, a.Root())
	require.NotEqual(t, a.Root(), b.Root())
}

func TestAReachingNodeWaitsReachForForWhatItCannotReach(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	require.Same(t, in, servicetest.Reaching(in))
	require.Equal(t, servicetest.ReachFor, rpc.RetryOf(in).For)
	require.Greater(t, rpc.RetryOf(in).For, time.Second)
}

func TestMeetConnectsANodeAndFindsItServing(t *testing.T) {
	mn := peertest.Net(t)
	from := servicetest.New(t, mn)
	at := servicetest.New(t, mn)
	serve(t, at)
	require.NotEqual(t, network.Connected, from.Host().Network().Connectedness(at.ID()))

	servicetest.Meet(t, mn, from, at, served)
	require.Equal(t, network.Connected, from.Host().Network().Connectedness(at.ID()))
	require.Contains(t, discovery.Find(from, served).Known(), at.ID())

	other := servicetest.New(t, mn, from)
	serve(t, other)
	servicetest.Finds(t, from, served, at.ID(), other.ID())
}

// A node that lost its connection to another is waited on until it is connected
// again and its discovery names the other once more. Nodes serving nothing of the
// protocol, and the node itself, are not waited on.
func TestRejoinedWaitsForAConnectionLostToComeBack(t *testing.T) {
	mn := peertest.Net(t)
	from := servicetest.New(t, mn)
	at := servicetest.New(t, mn, from)
	quiet := servicetest.New(t, mn, from)
	serve(t, from)
	serve(t, at)
	servicetest.Finds(t, from, served, at.ID())

	require.NoError(t, from.Host().Network().ClosePeer(at.ID()))
	require.NoError(t, from.Host().Connect(t.Context(), at.Host().Peerstore().PeerInfo(at.ID())))

	servicetest.Rejoined(t, from, served, from, at, quiet)
	require.Equal(t, network.Connected, from.Host().Network().Connectedness(at.ID()))
	require.Contains(t, discovery.Find(from, served).Known(), at.ID())
	require.NotContains(t, discovery.Find(from, served).Known(), quiet.ID())
}

// Two nodes whose news of each other's protocols was lost are told again by a new
// connection.
func TestToldTellsNodesWhatTheOthersServe(t *testing.T) {
	mn := peertest.Net(t)
	a := servicetest.New(t, mn)
	b := servicetest.New(t, mn, a)
	c := servicetest.New(t, mn, a, b)
	serve(t, b)
	require.Eventually(t, func() bool {
		book, err := a.Host().Peerstore().GetProtocols(b.ID())
		return err == nil && slices.Contains(book, served)
	}, 10*time.Second, 10*time.Millisecond, "identify never pushed what b serves")

	require.NoError(t, a.Host().Peerstore().RemoveProtocols(b.ID(), served))
	servicetest.Told(t, a, b, c)

	book, err := a.Host().Peerstore().GetProtocols(b.ID())
	require.NoError(t, err)
	require.Contains(t, book, served)
}

// A node that served and closed is still named by discovery, and nothing answers
// there.
func TestGoneLeavesAClosedNodeNamed(t *testing.T) {
	mn := peertest.Net(t)
	from := servicetest.New(t, mn)
	at := mn.Mock(t.Context())

	servicetest.Gone(t, mn, from, at, served)
	require.Contains(t, discovery.Find(from, served).Known(), at.ID())
	require.Error(t, from.Host().Connect(t.Context(), at.Host().Peerstore().PeerInfo(at.ID())))
}

func TestAServiceReadsItsOwnSection(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	in.Configure("configured", portSection(4242).decode)
	in.Configure("refused", refusing)

	got := settings{Port: 1}
	require.NoError(t, in.For(t, "configured").Config(&got))
	require.Equal(t, 4242, got.Port)

	untouched := settings{Port: 1}
	require.NoError(t, in.For(t, "unconfigured").Config(&untouched))
	require.Equal(t, 1, untouched.Port)

	require.ErrorIs(t, in.For(t, "refused").Config(&untouched), errRefused)
}

func TestAServiceSeesTheInstanceThroughItsOwnScope(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	before := time.Now()
	h := in.For(t, "seen")

	require.Equal(t, in.ID(), h.Peer().ID())
	require.True(t, h.Peer() == servicetest.As(in, "seen").Peer(), "one name is one scope")
	require.False(t, h.Peer() == servicetest.As(in, "other").Peer(), "two names are two scopes")
	require.Equal(t, in.Root(), h.Root())
	require.Equal(t, "servicetest", h.Cloud())
	require.Empty(t, h.Region())
	now := h.Now()
	require.False(t, now.Before(before))
	require.False(t, now.After(time.Now()))
}

func TestAScopeThatCannotBeMadePanics(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	defer func() {
		require.Contains(t, fmt.Sprint(recover()), "servicetest: a/b's scope of the instance")
	}()
	servicetest.As(in, "a/b")
	t.Fatal("As made a scope of a name with a slash")
}

// What runs on an instance is the service's own raft groups first, then what the
// instance carries and what it started, in order.
func TestRunningIsTheGroupsThenWhatTheInstanceRuns(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	in.Carry("catalog")
	s := &recorded{}
	t.Run("started", func(t *testing.T) {
		in.For(t, "first")
		in.Start(t, "first", s)
		require.True(t, s.started.Load())
		require.False(t, s.closed.Load())

		running := in.For(t, "second").Running()
		require.Len(t, running, 3)
		require.Implements(t, (*raft.Groups)(nil), running[0].Service)
		require.Equal(t, service.Running{Service: "catalog"}, running[1])
		require.Equal(t, service.Running{Name: "first", Service: s}, running[2])
	})
	require.True(t, s.closed.Load(), "a started service was not closed with its test")
}

func TestAServiceOpensRealRaftGroups(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	groups, ok := service.Get[raft.Groups](in.For(t, "grouped"))
	require.True(t, ok)

	group, err := groups.Group("servicetest")
	require.NoError(t, err)
	t.Cleanup(func() { group.Close() })
	require.NoError(t, group.WaitForLeader(t.Context()))
	require.NoError(t, group.Set("k", []byte("v"), 5*time.Second))
	v, ok := group.Get("k")
	require.True(t, ok)
	require.Equal(t, "v", string(v))
}

// A genesis.yaml in the instance's directory is taken by the first service made,
// given to it and every later one, and removed once that service starts.
func TestAGenesisIsTakenOnceAndRemovedWhenItsServiceStarts(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	path := filepath.Join(in.Root(), genesis.Name)
	require.NoError(t, os.WriteFile(path, []byte("key: genesis\n"), 0o600))

	taken, ok := service.Get[*genesis.File](in.For(t, "first"))
	require.True(t, ok)
	require.Equal(t, "genesis", taken.Key)
	require.FileExists(t, path)

	in.Start(t, "first", &recorded{})
	require.NoFileExists(t, path)

	later, ok := service.Get[*genesis.File](in.For(t, "second"))
	require.True(t, ok)
	require.Same(t, taken, later)
	in.Start(t, "second", &recorded{})
}
