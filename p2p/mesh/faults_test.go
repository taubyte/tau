package mesh

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
)

const echoed = protocol.ID("/tau/test/mesh-faults")

// quiet is a profile whose one fault never strikes: its peers are under faults, and
// nothing happens to their streams.
var quiet = peer.Profile{Name: "quiet", Faults: []peer.Fault{peer.Delayed{}}}

// faulted is a mesh of two real peers whose streams meet profile's faults drawn
// from seed, b answering echoed with what it reads.
func faulted(t *testing.T, profile peer.Profile, seed uint64) (*Mesh, peer.Node, peer.Node) {
	t.Setenv(peertest.FaultsEnv, "")
	m, err := New(t.Context(), t.Name())
	require.NoError(t, err)
	t.Cleanup(m.Close)
	m.faults = newFaults(m.ctx, peer.NewFaults(profile, seed))
	a, err := m.Add(nil)
	require.NoError(t, err)
	b, err := m.Add(nil)
	require.NoError(t, err)
	b.Host().SetStreamHandler(echoed, echo)
	return m, a, b
}

func echo(s network.Stream) {
	io.Copy(s, s)
	s.Close()
}

// beneath is n's host beneath its faults.
func beneath(m *Mesh, n peer.Node) host.Host {
	m.faults.mu.Lock()
	defer m.faults.mu.Unlock()
	return m.faults.hosts[n.ID()]
}

// A RUN THAT NAMES A PROFILE PUTS EVERY PEER UNDER ITS FAULTS, and each still
// reaches its own protocols; a run that names none, or one with no faults, leaves
// its peers as they are, and one naming a profile there is not is refused.
func TestARunNamingAProfilePutsItsPeersUnderItsFaults(t *testing.T) {
	t.Setenv(peertest.FaultsEnv, "lossy")
	t.Setenv(peertest.SeedEnv, "7")
	m, err := New(t.Context(), "named")
	require.NoError(t, err)
	defer m.Close()
	require.NotNil(t, m.faults)
	n, err := m.Add(nil)
	require.NoError(t, err)
	_, under := n.(faultedNode)
	require.True(t, under)
	require.True(t, rpc.Self(n.Host()) == n.Host(), "a peer under faults no longer reaches itself")
	scoped, err := n.Scope("scoped")
	require.NoError(t, err)
	require.True(t, scoped.Host() == n.Host(), "a scope's host escapes the faults")
	_, err = n.Scope("")
	require.Error(t, err)

	for _, name := range []string{"", "reliable"} {
		t.Setenv(peertest.FaultsEnv, name)
		m, err := New(t.Context(), "unnamed")
		require.NoError(t, err)
		require.Nil(t, m.faults)
		n, err := m.Add(nil)
		require.NoError(t, err)
		_, under := n.(faultedNode)
		require.False(t, under, "TAU_FAULTS=%q", name)
		m.Close()
	}

	t.Setenv(peertest.FaultsEnv, "unheard-of")
	_, err = New(t.Context(), "refused")
	require.ErrorContains(t, err, "unheard-of")
}

// counting is a host that counts the streams it opens.
type counting struct {
	host.Host
	opened atomic.Int32
}

func (h *counting) NewStream(ctx context.Context, p peercore.ID, pids ...protocol.ID) (network.Stream, error) {
	h.opened.Add(1)
	return h.Host.NewStream(ctx, p, pids...)
}

// A REFUSED STREAM REACHES NOTHING on a real host, as a dial that failed.
func TestARefusedStreamReachesNothingOnARealHost(t *testing.T) {
	m, a, b := faulted(t, peer.Profile{Name: "refusing", Faults: []peer.Fault{peer.Refused{Rate: 1}}}, 1)
	_, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, peer.ErrRefused)

	counted := &counting{Host: beneath(m, a)}
	_, err = faultyHost{Host: counted, net: m.faults}.NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, peer.ErrRefused)
	require.Zero(t, counted.opened.Load(), "a refused stream was opened")
}

func TestADelayedStreamOpensLateOnARealHost(t *testing.T) {
	_, a, b := faulted(t, peer.Profile{Name: "late", Faults: []peer.Fault{peer.Delayed{Rate: 1, For: peer.Span{Min: 50 * time.Millisecond, Max: 50 * time.Millisecond}}}}, 1)
	began := time.Now()
	require.Equal(t, "answered", call(t, a, b))
	require.GreaterOrEqual(t, time.Since(began), 50*time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := a.Host().NewStream(ctx, b.ID(), echoed)
	require.ErrorIs(t, err, context.Canceled)
}

// A RESET STREAM FAILS ON EITHER END of a real link, and the other end reads the
// reset. The opening end is shown against a peer that answers beneath its faults:
// a real answering end acknowledges the protocol only with its first write, so
// one that resets first fails the opening itself.
func TestAResetStreamFailsOnEitherEndOfARealLink(t *testing.T) {
	m, a, b := faulted(t, peer.Profile{Name: "resetting", Faults: []peer.Fault{peer.Reset{Rate: 1, Within: 1}}}, 1)
	beneath(m, b).SetStreamHandler(echoed, echo)
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("lost"))
	require.ErrorIs(t, err, network.ErrReset)

	read := make(chan error, 1)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		_, err := s.Read(make([]byte, 1))
		read <- err
	})
	require.NoError(t, beneath(m, a).Peerstore().AddProtocols(b.ID(), echoed))
	s, err = beneath(m, a).NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("asked"))
	require.NoError(t, err)
	require.ErrorIs(t, <-read, network.ErrReset, "the answering end did not reset")
	_, err = io.ReadAll(s)
	require.ErrorIs(t, err, network.ErrReset)
}

// A LOST ANSWER WAS ANSWERED on a real host: the peer ran what it was asked, and
// its answer never arrived.
func TestALostAnswerRanAndNeverArrivedOnARealHost(t *testing.T) {
	_, a, b := faulted(t, peer.Profile{Name: "answerless", Faults: []peer.Fault{peer.LostAnswer{Rate: 1, Within: 1}}}, 1)
	ran := make(chan string, 1)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		asked := make([]byte, 3)
		io.ReadFull(s, asked)
		ran <- string(asked)
		s.Write(asked)
		s.Close()
	})
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("run"))
	require.NoError(t, err)
	_, err = s.Read(make([]byte, 3))
	require.ErrorIs(t, err, network.ErrReset)
	require.Equal(t, "run", <-ran)
}

// A CUT PAIR OF REAL PEERS CANNOT REACH EACH OTHER either way, and a pair already
// apart is left as it is.
func TestACutPairOfRealPeersCannotReachEachOther(t *testing.T) {
	m, a, b := faulted(t, peer.Profile{Name: "cutting", Faults: []peer.Fault{peer.Cut{Rate: 1, For: peer.Span{Min: time.Hour}}}}, 1)
	_, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, peer.ErrCut)
	_, err = b.Host().NewStream(t.Context(), a.ID(), echoed)
	require.ErrorIs(t, err, peer.ErrCut)
	require.True(t, m.faults.IsCut(b.ID(), a.ID()))
	require.NoError(t, m.faults.Cut(a.ID(), b.ID(), time.Hour))
	require.Len(t, m.faults.joins, 1)

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = a.Host().NewStream(ctx, "nowhere", echoed)
	require.Error(t, err)
	require.False(t, errors.Is(err, peer.ErrCut), "a peer off the mesh was cut")
}

// A CUT CLOSES ITS PAIR'S CONNECTIONS, resetting what they carried, and once it
// ends the pair connects again.
func TestACutClosesItsPairsConnectionsUntilItEnds(t *testing.T) {
	m, a, b := faulted(t, quiet, 1)
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("hi"))
	require.NoError(t, err)
	_, err = io.ReadFull(s, make([]byte, 2))
	require.NoError(t, err)

	require.NoError(t, m.faults.Cut(a.ID(), b.ID(), 500*time.Millisecond))
	_, err = io.ReadAll(s)
	require.Error(t, err, "a stream outlived its pair's cut")
	_, err = a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, peer.ErrCut)

	require.Eventually(t, func() bool { return !m.faults.IsCut(a.ID(), b.ID()) }, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		return beneath(m, a).Network().Connectedness(b.ID()) == network.Connected
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, "answered", call(t, a, b))
}

// A CLOSED MESH CUTS AND JOINS NOTHING.
func TestAClosedMeshCutsAndJoinsNothing(t *testing.T) {
	m, a, b := faulted(t, quiet, 1)
	require.NoError(t, m.faults.Cut(a.ID(), b.ID(), time.Hour))
	m.Close()
	require.Nil(t, m.faults.joins)
	m.faults.join(a.ID(), b.ID())
	require.NoError(t, m.faults.Cut(a.ID(), b.ID(), time.Hour))
	require.Nil(t, m.faults.joins)
	require.False(t, m.faults.IsCut(a.ID(), b.ID()))
}

func TestAMatchedProtocolIsUnderTheFaultsToo(t *testing.T) {
	m, a, b := faulted(t, peer.Profile{Name: "resetting", Faults: []peer.Fault{peer.Reset{Rate: 1, Within: 1}}}, 1)
	read := make(chan error, 1)
	b.Host().SetStreamHandlerMatch("/tau/test/matched", func(p protocol.ID) bool {
		return strings.HasPrefix(string(p), "/tau/test/matched")
	}, func(s network.Stream) {
		_, err := s.Read(make([]byte, 1))
		read <- err
	})
	under := beneath(m, a)
	require.NoError(t, under.Peerstore().AddProtocols(b.ID(), "/tau/test/matched/1"))
	s, err := under.NewStream(t.Context(), b.ID(), "/tau/test/matched/1")
	require.NoError(t, err)
	_, err = s.Write([]byte("asked"))
	require.NoError(t, err)
	require.ErrorIs(t, <-read, network.ErrReset)
}

// THE SAME SEED REPLAYS THE SAME FAULTS ON REAL HOSTS, whatever keys their peers
// drew, and another seed draws others.
func TestASeedReplaysItsFaultsOnRealHosts(t *testing.T) {
	profile := peer.Profile{Name: "replayed", Faults: []peer.Fault{
		peer.Refused{Rate: 0.3},
		peer.Delayed{Rate: 0.3, For: peer.Span{Max: 2 * time.Millisecond}},
		peer.LostAnswer{Rate: 0.3, Within: 1},
	}}
	run := func(seed uint64) []string {
		_, a, b := faulted(t, profile, seed)
		out := make([]string, 0, 40)
		for range 40 {
			out = append(out, call(t, a, b))
		}
		return out
	}
	first := run(1)
	require.Equal(t, first, run(1))
	require.NotEqual(t, first, run(2))
	for _, became := range []string{"refused", "lost", "answered"} {
		require.Contains(t, first, became)
	}
}

// call is what became of one call a makes to b: refused, answered, or its answer
// lost.
func call(t *testing.T, a, b peer.Node) string {
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	if errors.Is(err, peer.ErrRefused) {
		return "refused"
	}
	require.NoError(t, err)
	defer s.Close()
	_, err = s.Write([]byte("ping"))
	require.NoError(t, err)
	if _, err := io.ReadFull(s, make([]byte, 4)); err != nil {
		require.ErrorIs(t, err, network.ErrReset)
		return "lost"
	}
	return "answered"
}
