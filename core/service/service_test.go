package service

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
)

// fake is an instance with one peer and the handles it was told about; it finds
// other nodes by its peer's own discovery.
type fake struct {
	peer.Node
	*Served
	running []Running
}

func newFake(t *testing.T, mn *peer.Mocknet) *fake {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return &fake{Node: p, Served: &Served{}}
}

func (f *fake) Peer() peer.Node    { return f.Node }
func (f *fake) Running() []Running { return f.running }
func (f *fake) Cloud() string      { return "test" }
func (*fake) Region() string       { return "" }
func (*fake) Now() time.Time       { return time.Now() }
func (f *fake) Root() string       { return "" }
func (f *fake) Config(any) error   { return nil }

var _ Host = (*fake)(nil)

type answer string

// store is a service answering what it holds.
type store struct{ held answer }

func (store) Descriptor() Descriptor { return Descriptor{} }

func (store) Start(context.Context) error { return nil }
func (store) Close() error                { return nil }

const storeProtocol = "/tau/store/v2"

// answering dials a store answering with its answer, noting the node it was dialled
// at.
type answering struct {
	answer answer
	at     *libp2ppeer.ID
}

func (a answering) Dial(_ host.Host, p libp2ppeer.ID) (answer, error) {
	if a.at != nil {
		*a.at = p
	}
	return a.answer, nil
}

// stores dials the store a lone peer runs, noting the node it was dialled at.
type stores struct{ at *libp2ppeer.ID }

func (s stores) Dial(_ host.Host, p libp2ppeer.ID) (store, error) {
	*s.at = p
	return store{}, nil
}

// listen serves storeProtocol on h, as a service's Start does.
func listen(t *testing.T, h host.Host) {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), h, storeProtocol, http.NewServeMux())
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
}

// elsewhere is a node on mn serving storeProtocol, connected to from, once from's
// discovery finds it.
func elsewhere(t *testing.T, mn *peer.Mocknet, from peer.Node) peer.Node {
	t.Helper()
	far := mn.Mock(t.Context())
	t.Cleanup(far.Close)
	listen(t, far.Host())
	require.NoError(t, mn.LinkAll())
	require.NoError(t, from.Host().Connect(t.Context(), far.Host().Peerstore().PeerInfo(far.ID())))
	require.Eventually(t, func() bool {
		return slices.Contains(discovery.Find(from, storeProtocol).Known(), far.ID())
	}, 10*time.Second, 10*time.Millisecond)
	return far
}

// A service this node serves is dialled here, over the route its host keeps to
// itself, before any other node discovery names.
func TestAServiceThisNodeServesIsDialledHere(t *testing.T) {
	mn := peertest.Net(t)
	h := newFake(t, mn)
	far := elsewhere(t, mn, h)
	listen(t, h.Host())

	var at libp2ppeer.ID
	got, err := Reach(h, storeProtocol, answering{answer: "here", at: &at}).Now(t.Context())
	require.NoError(t, err)
	require.Equal(t, answer("here"), got)
	require.Equal(t, h.ID(), at)
	require.Equal(t, []libp2ppeer.ID{far.ID()}, Serving(h, storeProtocol), "the others")
}

func TestAServiceElsewhereIsDialledOnANodeDiscoveryNames(t *testing.T) {
	mn := peertest.Net(t)
	h := newFake(t, mn)
	far := elsewhere(t, mn, h)

	var at libp2ppeer.ID
	r := Reach(h, storeProtocol, answering{answer: "far", at: &at})
	got, err := r.Now(t.Context())
	require.NoError(t, err)
	require.Equal(t, answer("far"), got)
	require.Equal(t, far.ID(), at)
	require.Equal(t, []libp2ppeer.ID{far.ID()}, Serving(h, storeProtocol))

	alone := newFake(t, mn)
	nowhere := Reach(alone, storeProtocol, answering{})
	_, err = nowhere.Now(t.Context())
	require.ErrorIs(t, err, ErrNoneRuns)
}

func TestANodeNamesItselfFirstForWhatItServes(t *testing.T) {
	mn := peertest.Net(t)
	h := newFake(t, mn)
	far, farther := elsewhere(t, mn, h), elsewhere(t, mn, h)
	others := []libp2ppeer.ID{far.ID(), farther.ID()}

	found, err := Found(h, storeProtocol)
	require.NoError(t, err)
	require.ElementsMatch(t, others, found)

	h.Serve(storeProtocol, store{})
	found, err = Found(h, storeProtocol)
	require.NoError(t, err)
	require.ElementsMatch(t, others, found, "what it holds is not what it listens on")

	listen(t, h.Host())
	found, err = Found(h, storeProtocol)
	require.NoError(t, err)
	require.Equal(t, h.ID(), found[0])
	require.ElementsMatch(t, others, found[1:])
	require.ElementsMatch(t, others, Serving(h, storeProtocol))

	local, ok := h.Local(storeProtocol)
	require.True(t, ok)
	require.Equal(t, store{}, local)
	_, ok = h.Local("/tau/other/v2")
	require.False(t, ok)
}

func TestANodeWithNoP2PHoldsWhatItServes(t *testing.T) {
	var served Served
	served.Serve(storeProtocol, store{})
	_, ok := served.Local(storeProtocol)
	require.True(t, ok)
}

func TestNobodyFoundIsNobodyToAsk(t *testing.T) {
	mn := peertest.Net(t)
	h := newFake(t, mn)
	r := Reach(h, storeProtocol, answering{})
	_, err := r.Now(t.Context())
	require.ErrorIs(t, err, ErrNoneRuns)
	require.Empty(t, Serving(h, storeProtocol))
	_, err = Found(h, storeProtocol)
	require.ErrorIs(t, err, ErrNoneRuns)
}

// recorder is a service that keeps the host it was made on.
type recorder struct {
	host Host
	err  error
}

func (r *recorder) Descriptor() Descriptor { return Descriptor{} }

func (r *recorder) Start(context.Context) error { return r.err }
func (r *recorder) Close() error                { return nil }

func TestALonePeerRunsServicesBesideEachOther(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	l := On(p, "cloud")

	first, second := &recorder{host: loneHostOf(t, l, "first")}, &recorder{host: loneHostOf(t, l, "second")}
	require.NoError(t, l.Start(t.Context(), "first", first))
	require.NoError(t, l.Start(t.Context(), "second", second))

	h := second.host
	require.Equal(t, p.ID(), h.Peer().ID())
	require.NotSame(t, p.Store(), h.Peer().Store(), "a service keeps what it keeps in a store of its own")
	require.NotSame(t, first.host.Peer().Store(), h.Peer().Store(), "two services share a store")
	_, err := l.Host("")
	require.Error(t, err, "a service with no name has no scope")
	require.Equal(t, "cloud", h.Cloud())
	require.Empty(t, h.Root())
	require.Empty(t, h.Region(), "a lone peer is in a cloud with no regions")
	require.WithinDuration(t, time.Now(), h.Now(), time.Minute)
	require.NoError(t, h.Config(new(answer)))
	got, ok := Get[*recorder](h)
	require.True(t, ok)
	require.Same(t, first, got, "what started before it")
	require.Len(t, h.Running(), 2)

	refused := &recorder{host: loneHostOf(t, l, "refused"), err: errors.New("no")}
	require.Error(t, l.Start(t.Context(), "refused", refused))
	require.Len(t, h.Running(), 2, "a service that failed to start is not running")
}

func loneHostOf(t *testing.T, l *Lone, name string) Host {
	t.Helper()
	h, err := l.Host(name)
	require.NoError(t, err)
	return h
}

// serving is a service that listens on storeProtocol on the node it was made on.
type serving struct {
	store
	h Host
	t *testing.T
}

func (s serving) Descriptor() Descriptor { return Descriptor{} }

func (s serving) Start(context.Context) error {
	listen(s.t, s.h.Peer().Host())
	return nil
}

func TestAServiceOnALonePeerIsReachedByTheNextOnThatPeer(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	l := On(p, "cloud")
	require.NoError(t, l.Start(t.Context(), "store", serving{store: store{held: "lone"}, h: loneHostOf(t, l, "store"), t: t}))

	next := &recorder{host: loneHostOf(t, l, "next")}
	require.NoError(t, l.Start(t.Context(), "next", next))
	var at libp2ppeer.ID
	_, err := Reach(next.host.Peer(), storeProtocol, stores{at: &at}).Now(t.Context())
	require.NoError(t, err)
	require.Equal(t, p.ID(), at)
	found, err := Found(next.host.Peer(), storeProtocol)
	require.NoError(t, err)
	require.Equal(t, []libp2ppeer.ID{p.ID()}, found)
}

func TestANilServedKeepsNothing(t *testing.T) {
	var served *Served
	served.Serve(storeProtocol, store{})
	_, ok := served.Local(storeProtocol)
	require.False(t, ok)
}

func TestTheFirstToServeAProtocolIsWhatTheNodeServesItWith(t *testing.T) {
	mn := peertest.Net(t)
	h := newFake(t, mn)
	h.Serve(storeProtocol, store{held: "mocked"})
	h.Serve(storeProtocol, store{held: "shipped"})
	got, ok := Local[store](h, storeProtocol)
	require.True(t, ok)
	require.Equal(t, answer("mocked"), got.held, "a later service replaced what the composer served first")
}
