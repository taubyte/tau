package peer

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
)

const echoed = protocol.ID("/tau/test/faults")

// quiet is a profile whose one fault never strikes: its nodes' hosts are wrapped,
// and nothing happens to their streams.
var quiet = Profile{Name: "quiet", Faults: []Fault{Delayed{}}}

func faultyNet(t testing.TB, profile Profile) *Mocknet {
	m := NewFaultyMocknet(profile, 1)
	t.Cleanup(func() { m.Close() })
	return m
}

// pair is two linked, connected nodes on m, b answering echoed with what it reads.
func pair(t *testing.T, m *Mocknet) (Node, Node) {
	a, b := m.Mock(t.Context()), m.Mock(t.Context())
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	require.NoError(t, m.LinkAll())
	require.NoError(t, a.Host().Connect(t.Context(), peercore.AddrInfo{ID: b.ID(), Addrs: b.Host().Addrs()}))
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		io.Copy(s, s)
		s.Close()
	})
	return a, b
}

// linked is two linked nodes on m that never connect, so no stream passes between
// them but a test's own: a connected pair's gossip and routing open theirs as soon
// as identify says what each serves, and a fault planned for every stream strikes
// those too.
func linked(t *testing.T, m *Mocknet) (Node, Node) {
	t.Helper()
	a, b := m.Mock(t.Context()), m.Mock(t.Context())
	t.Cleanup(a.Close)
	t.Cleanup(b.Close)
	require.NoError(t, m.LinkAll())
	return a, b
}

// unfaulted is n's host under its faults.
func unfaulted(n Node) network.Network { return n.(*node).host.(faulty).Host.Network() }

// THE SAME SEED PLANS THE SAME FAULTS for the same streams, whatever ids its nodes
// drew, and another seed plans others.
func TestASeedReplaysItsFaults(t *testing.T) {
	run := func(seed uint64, a, b peercore.ID) []plan {
		f := newFaulting(Lossy, seed)
		f.made(a)
		f.made(b)
		var out []plan
		for range 500 {
			out = append(out, f.plan(a, b, echoed, network.DirOutbound), f.plan(b, a, echoed, network.DirInbound))
		}
		return out
	}
	first := run(1, "a", "b")
	require.Equal(t, first, run(1, "other-a", "other-b"))
	require.NotEqual(t, first, run(2, "a", "b"))
	require.True(t, slices.ContainsFunc(first, func(p plan) bool { return p.refuse }), "500 streams under lossy and none refused")
	require.True(t, slices.ContainsFunc(first, func(p plan) bool { return p.reset > 0 }), "500 streams under lossy and none reset")
}

func TestProfilesAreFoundByName(t *testing.T) {
	for _, p := range Profiles() {
		found, err := ProfileNamed(p.Name)
		require.NoError(t, err)
		require.Equal(t, p.Name, found.Name)
	}
	_, err := ProfileNamed("unheard-of")
	require.ErrorContains(t, err, "lossy")
}

func TestASpanIsDrawnWithinItself(t *testing.T) {
	f := newFaulting(Reliable, 1)
	s := Span{Min: time.Millisecond, Max: 2 * time.Millisecond}
	for i := range uint64(100) {
		d := s.draw(f.draw(i))
		require.GreaterOrEqual(t, d, s.Min)
		require.LessOrEqual(t, d, s.Max)
	}
	require.Equal(t, time.Second, Span{Min: time.Second}.draw(f.draw(0)))
}

// A REFUSED STREAM REACHES NOTHING, as a dial that failed.
func TestARefusedStreamReachesNothing(t *testing.T) {
	m := faultyNet(t, Profile{Name: "refusing", Faults: []Fault{Refused{Rate: 1}}})
	a, b := linked(t, m)
	counted := &counting{Host: a.(*node).host.(faulty).Host}
	_, err := faulty{Host: counted, net: m}.NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, ErrRefused)
	require.Zero(t, counted.opened.Load(), "a refused stream was opened")
	require.Equal(t, uint64(1), m.Faulted(a.ID(), b.ID()))
	require.Zero(t, NewMocknet().Faulted(a.ID(), b.ID()), "a reliable network faults nothing")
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

func TestADelayedStreamOpensLate(t *testing.T) {
	m := faultyNet(t, Profile{Name: "late", Faults: []Fault{Delayed{Rate: 1, For: Span{Min: 50 * time.Millisecond, Max: 50 * time.Millisecond}}}})
	a, b := pair(t, m)
	began := time.Now()
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	s.Reset()
	require.GreaterOrEqual(t, time.Since(began), 50*time.Millisecond)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = a.Host().NewStream(ctx, b.ID(), echoed)
	require.ErrorIs(t, err, context.Canceled)
}

// A RESET WRITE IS LOST, and the peer reads the reset.
func TestAResetWriteIsLostAndItsPeerSeesTheReset(t *testing.T) {
	m := faultyNet(t, quiet)
	a, b := pair(t, m)
	read := make(chan error, 1)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		_, err := io.ReadAll(s)
		read <- err
	})
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("asked"))
	require.NoError(t, err)
	reset := m.faults.on(plan{reset: 1}, s)
	require.Zero(t, m.Faulted(a.ID(), b.ID()))
	_, err = reset.Write([]byte("lost"))
	require.ErrorIs(t, err, network.ErrReset)
	require.Equal(t, uint64(1), m.Faulted(b.ID(), a.ID()), "a reset is a fault between the pair, whichever end it is on")
	_, err = reset.Write([]byte("after"))
	require.ErrorIs(t, err, network.ErrReset)
	_, err = reset.Read(make([]byte, 1))
	require.ErrorIs(t, err, network.ErrReset)
	select {
	case err := <-read:
		require.ErrorIs(t, err, network.ErrReset)
	case <-time.After(5 * time.Second):
		t.Fatal("the peer never read the reset")
	}
}

// A STREAM A PEER OPENED IS RESET ON THE ANSWERING END TOO, which its opener reads.
func TestAnAnsweringEndResets(t *testing.T) {
	m := faultyNet(t, Profile{Name: "resetting", Faults: []Fault{Reset{Rate: 1, Within: 1}}})
	a, b := pair(t, m)
	read := make(chan error, 1)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) {
		_, err := s.Read(make([]byte, 1))
		read <- err
	})
	require.NoError(t, a.Host().Peerstore().AddProtocols(b.ID(), echoed))
	s, err := a.(*node).host.(faulty).Host.NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	_, err = s.Write([]byte("asked"))
	require.NoError(t, err)
	require.ErrorIs(t, <-read, network.ErrReset)
	_, err = io.ReadAll(s)
	require.ErrorIs(t, err, network.ErrReset)
}

// A LOST ANSWER WAS ANSWERED: the peer ran what it was asked, and its answer never
// arrived.
func TestALostAnswerRanAndNeverArrived(t *testing.T) {
	m := faultyNet(t, Profile{Name: "answerless", Faults: []Fault{LostAnswer{Rate: 1, Within: 1}}})
	a, b := pair(t, m)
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

// A READ RESET BEFORE IT RETURNS loses what had arrived.
func TestAResetReadLosesWhatArrived(t *testing.T) {
	m := faultyNet(t, quiet)
	a, b := pair(t, m)
	b.Host().SetStreamHandler(echoed, func(s network.Stream) { s.Write([]byte("hi")) })
	s, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.NoError(t, err)
	require.Same(t, s, m.faults.on(plan{}, s))
	_, err = m.faults.on(plan{reset: 1}, s).Read(make([]byte, 2))
	require.ErrorIs(t, err, network.ErrReset)
}

// cutting cuts a pair for an hour at the first stream either opens.
var cutting = Profile{Name: "cutting", Faults: []Fault{Cut{Rate: 1, For: Span{Min: time.Hour}}}}

// A CUT PAIR CANNOT REACH EACH OTHER, and LinkAll leaves it cut. Whichever stream
// cut it, the pair's gossip's or the test's, the test's was struck.
func TestACutPairCannotReachEachOther(t *testing.T) {
	m := faultyNet(t, cutting)
	a, b := pair(t, m)
	_, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, ErrCut)
	require.NotZero(t, m.Faulted(b.ID(), a.ID()))
	require.Eventually(t, func() bool {
		return unfaulted(a).Connectedness(b.ID()) != network.Connected
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, m.LinkAll())
	require.Empty(t, m.net.LinksBetweenPeers(a.ID(), b.ID()), "LinkAll joined a cut pair")
	require.NoError(t, m.cut(a.ID(), b.ID(), time.Hour), "a pair already cut is left as it is")
	require.Len(t, m.faults.joins, 1)
}

// A STREAM A CUT STOPS IS ONE FAULT between its pair, seen from either end.
func TestAStreamACutStopsIsOneFault(t *testing.T) {
	m := faultyNet(t, cutting)
	a, b := linked(t, m)
	_, err := a.Host().NewStream(t.Context(), b.ID(), echoed)
	require.ErrorIs(t, err, ErrCut)
	require.Equal(t, uint64(1), m.Faulted(b.ID(), a.ID()))
	require.Equal(t, uint64(1), m.Faulted(a.ID(), b.ID()))
}

// ONCE A CUT ENDS its pair is linked and connected again, as peering reconnects
// its peers.
func TestACutPairIsJoinedAgainOnceTheCutEnds(t *testing.T) {
	m := faultyNet(t, quiet)
	a, b := pair(t, m)
	require.NoError(t, m.cut(a.ID(), b.ID(), 100*time.Millisecond))
	require.Empty(t, m.net.LinksBetweenPeers(a.ID(), b.ID()))
	require.Eventually(t, func() bool {
		return unfaulted(a).Connectedness(b.ID()) == network.Connected
	}, 5*time.Second, 10*time.Millisecond)
}

func TestACutWithAClosedNodeIsNotJoined(t *testing.T) {
	m := faultyNet(t, quiet)
	a, b := pair(t, m)
	require.NoError(t, m.cut(a.ID(), b.ID(), time.Hour))
	b.Close()
	m.join(a.ID(), b.ID())
	require.Empty(t, m.net.LinksBetweenPeers(a.ID(), b.ID()))
	require.NoError(t, m.cut(a.ID(), b.ID(), time.Hour), "a closed node is not cut")
	require.Len(t, m.faults.joins, 1)
}

func TestAClosedNetworkJoinsNothing(t *testing.T) {
	m := NewFaultyMocknet(quiet, 1)
	a, b := pair(t, m)
	require.NoError(t, m.cut(a.ID(), b.ID(), time.Hour))
	require.NoError(t, m.Close())
	require.Nil(t, m.faults.joins)
	m.join(a.ID(), b.ID())
	require.Empty(t, m.net.LinksBetweenPeers(a.ID(), b.ID()))
	require.NoError(t, m.cut(a.ID(), b.ID(), time.Hour))
	require.Nil(t, m.faults.joins)
}

// A LINK CARRIES WHAT IS WRITTEN ON IT LATE, by the latency drawn for its pair, and
// a profile with no stream faults leaves the host as it is.
func TestALinkTakesItsPairsLatency(t *testing.T) {
	m := faultyNet(t, Profile{Name: "far", Latency: Span{Min: 30 * time.Millisecond, Max: 30 * time.Millisecond}})
	a, b := pair(t, m)
	_, wrapped := a.(*node).host.(faulty)
	require.False(t, wrapped)
	links := m.net.LinksBetweenPeers(a.ID(), b.ID())
	require.Len(t, links, 1)
	require.Equal(t, 30*time.Millisecond, links[0].Options().Latency)
}

func TestAStreamToANodeOffTheNetworkIsNotCut(t *testing.T) {
	m := faultyNet(t, Profile{Name: "cutting", Faults: []Fault{Cut{Rate: 1, For: Span{Min: time.Hour}}}})
	a, _ := pair(t, m)
	_, err := a.Host().NewStream(t.Context(), "nowhere", echoed)
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrRefused))
}
