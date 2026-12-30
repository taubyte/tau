package manifests

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	manifestsv1 "github.com/taubyte/tau/pkg/proto/gen/tau/manifests/v1"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/manifests/client"
)

// watching is a raw session on a harness: its id, and what its stream said. A stream
// the network cuts ends the session, so what a session is promised holds only while
// its stream lasts; faulted says whether the network may have cut it.
type watching struct {
	id      string
	events  chan *protocolcachev1.WatchEvent
	ended   chan error
	over    bool
	faulted func() bool
}

// watch opens a session, opening it again while the network refuses the stream, as
// a reader does.
func watch(t testing.TB, h *harness, faulted func() bool) *watching {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var stream *connect.ServerStreamForClient[protocolcachev1.WatchEvent]
	err := rpctest.Sent(t, func() error {
		s, err := h.Client.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
		if err != nil {
			return err
		}
		if !s.Receive() {
			s.Close()
			if s.Err() == nil {
				return errors.New("the stream ended before its session")
			}
			return s.Err()
		}
		stream = s
		return nil
	})
	require.NoError(t, err, "the stream opens with its session")
	ready := stream.Msg().GetReady()
	require.NotNil(t, ready)
	require.NotEmpty(t, ready.GetSession())
	w := &watching{id: ready.GetSession(), events: make(chan *protocolcachev1.WatchEvent, 64), ended: make(chan error, 1), faulted: faulted}
	go func() {
		for stream.Receive() {
			w.events <- stream.Msg()
		}
		w.ended <- stream.Err()
	}()
	return w
}

// next is the next entries the session is told of, skipping beats, and false once
// its stream has ended, which only a stream the network cut may do.
func (w *watching) next(t *testing.T) ([]uint64, bool) {
	t.Helper()
	for !w.over {
		select {
		case e := <-w.events:
			if c := e.GetChanged(); c != nil {
				return c.GetEntries(), true
			}
		case err := <-w.ended:
			require.True(t, w.faulted(), "the session's stream ended: %v", err)
			w.over = true
		case <-time.After(10 * time.Second):
			t.Fatal("the session was never told")
		}
	}
	return nil, false
}

// told asserts the session is told want next, unless the network cut its stream.
func (w *watching) told(t *testing.T, want []uint64, msgAndArgs ...any) {
	t.Helper()
	if got, ok := w.next(t); ok {
		require.Equal(t, want, got, msgAndArgs...)
	}
}

func (w *watching) quiet(t *testing.T, for_ time.Duration) {
	t.Helper()
	deadline := time.After(for_)
	for {
		select {
		case e := <-w.events:
			require.Nil(t, e.GetChanged(), "nothing it holds changed, and it was told %v", e.GetChanged().GetEntries())
		case <-deadline:
			return
		}
	}
}

// bound asserts an answer was bound to the session, unless the network may have cut
// its stream, which ends the session: a read naming a session that ended is bound to
// nobody.
func (w *watching) bound(t *testing.T, header http.Header, err error, msgAndArgs ...any) {
	t.Helper()
	if !boundOf(t, header, err) {
		require.True(t, w.faulted(), msgAndArgs...)
	}
}

func bindTo[T any](req *connect.Request[T], session string, entry uint64) *connect.Request[T] {
	req.Header().Set(protocolcache.SessionHeader, session)
	req.Header().Set(protocolcache.EntryHeader, strconv.FormatUint(entry, 10))
	return req
}

// askBound is ask, the read bound to entry on session.
func askBound[Req, Res any](t testing.TB, call func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), req *Req, session string, entry uint64) (*connect.Response[Res], error) {
	t.Helper()
	return rpctest.Again(t, func() (*connect.Response[Res], error) {
		return call(t.Context(), bindTo(connect.NewRequest(req), session, entry))
	})
}

func boundOf(t *testing.T, header http.Header, err error) bool {
	t.Helper()
	if err != nil {
		var ce *connect.Error
		require.True(t, errors.As(err, &ce))
		return ce.Meta().Get(protocolcache.BoundHeader) == "1"
	}
	return header.Get(protocolcache.BoundHeader) == "1"
}

func publishHost(t *testing.T, h *harness, project string, revision uint64, hosts ...string) {
	t.Helper()
	_, err := h.Service.reg.Publish(t.Context(), client.Publication{
		Project: project, Environment: "prod", Revision: revision, Compiled: []byte(project + strconv.FormatUint(revision, 10)), Hosts: hosts,
	})
	require.NoError(t, err)
}

func memStore() Store { return NewMemStore() }

func TestAMissIsBoundAndItsClaimNamesTheEntry(t *testing.T) {
	untilIntact(t, memStore, func(t *testing.T, h *harness, faulted func() bool) {
		w := watch(t, h, faulted)

		_, err := askBound(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "shop.example.com"}, w.id, 7)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
		w.bound(t, nil, err, "an absence is an answer a reader may keep")

		publishHost(t, h, "shop", 1, "shop.example.com")
		w.told(t, []uint64{7})

		// The binding fired and is released: a second change names nobody.
		publishHost(t, h, "shop", 2)
		w.quiet(t, 200*time.Millisecond)
	})
}

func TestAnAnswerIsBoundAndAReadWithoutASessionIsNot(t *testing.T) {
	untilIntact(t, memStore, func(t *testing.T, h *harness, faulted func() bool) {
		publishHost(t, h, "shop", 1, "shop.example.com")
		w := watch(t, h, faulted)

		res, err := askBound(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "Shop.Example.com."}, w.id, 1)
		require.NoError(t, err)
		require.Equal(t, "shop", res.Msg.GetProject())
		w.bound(t, res.Header(), nil)

		plain, err := ask(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "shop.example.com"})
		require.NoError(t, err)
		require.False(t, boundOf(t, plain.Header(), nil), "a read naming no session is kept by nobody")

		unknown, err := askBound(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "shop.example.com"}, "not-a-session", 1)
		require.NoError(t, err)
		require.False(t, boundOf(t, unknown.Header(), nil), "nor one naming a session this node does not hold")

		// Released by the next publish that moves it.
		publishHost(t, h, "blog", 1, "shop.example.com.blog")
		w.quiet(t, 100*time.Millisecond)
		_, err = h.Service.reg.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("x")})
		require.NoError(t, err)
		w.told(t, []uint64{1}, "dropping the name is a change to what it was read from")
	})
}

func TestAForgottenEntryIsToldNothing(t *testing.T) {
	untilIntact(t, memStore, func(t *testing.T, h *harness, faulted func() bool) {
		w := watch(t, h, faulted)
		for _, entry := range []uint64{1, 2} {
			_, err := askBound(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "shop.example.com"}, w.id, entry)
			w.bound(t, nil, err)
		}
		_, err := ask(t, h.Client.Forget, &protocolcachev1.ForgetRequest{Session: w.id, Entries: []uint64{1}})
		require.NoError(t, err)
		_, err = ask(t, h.Client.Forget, &protocolcachev1.ForgetRequest{Session: "gone", Entries: []uint64{2}})
		require.NoError(t, err, "forgetting on a session that is gone is nothing to do")

		publishHost(t, h, "shop", 1, "shop.example.com")
		w.told(t, []uint64{2})
	})
}

func TestAViewIsToldWhenItsRevisionMoves(t *testing.T) {
	untilIntact(t, memStore, func(t *testing.T, h *harness, faulted func() bool) {
		_, err := h.Service.reg.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("v1"),
			Views: []client.View{{Destination: "region-1", Compiled: []byte("v1 region-1")}}})
		require.NoError(t, err)
		w := watch(t, h, faulted)

		res, err := askBound(t, h.Client.ResolveView, &manifestsv1.ViewRequest{Project: "shop", Environment: "prod", Destination: "region-1"}, w.id, 3)
		require.NoError(t, err)
		w.bound(t, res.Header(), nil)
		require.Equal(t, uint64(1), res.Msg.GetRevision())

		_, err = h.Service.reg.Publish(t.Context(), client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("v2"),
			Views: []client.View{{Destination: "region-1", Compiled: []byte("v2 region-1")}}})
		require.NoError(t, err)
		w.told(t, []uint64{3})

		pointer, err := askBound(t, h.Client.Resolve, &manifestsv1.ResolveRequest{Project: "shop", Environment: "prod"}, w.id, 5)
		require.NoError(t, err)
		w.bound(t, pointer.Header(), nil)
	})
}

func TestChangesThatComeTogetherAreToldTogether(t *testing.T) {
	untilIntact(t, memStore, func(t *testing.T, h *harness, faulted func() bool) {
		w := watch(t, h, faulted)
		var names []string
		for i := range 50 {
			name := "s" + strconv.Itoa(i) + ".example.com"
			names = append(names, name)
			_, err := askBound(t, h.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: name}, w.id, uint64(i))
			w.bound(t, nil, err)
		}
		publishHost(t, h, "shop", 1, names...)

		var told []uint64
		for len(told) < 50 {
			entries, ok := w.next(t)
			if !ok {
				return
			}
			told = append(told, entries...)
		}
		require.Len(t, told, 50)
		require.ElementsMatch(t, told, func() []uint64 {
			out := make([]uint64, 50)
			for i := range out {
				out[i] = uint64(i)
			}
			return out
		}())
	})
}

func TestAFullSessionBindsNoMore(t *testing.T) {
	limits := protocolcache.DefaultLimits
	limits.Entries = 1
	untilIntact(t, memStore, func(t *testing.T, mn *harness, faulted func() bool) {
		w := watch(t, mn, faulted)

		_, err := askBound(t, mn.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "a.example.com"}, w.id, 1)
		w.bound(t, nil, err)
		_, err = askBound(t, mn.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "b.example.com"}, w.id, 2)
		require.False(t, boundOf(t, nil, err), "past its limit an answer comes back, kept by nobody")
		_, err = askBound(t, mn.Client.ResolveHost, &manifestsv1.HostRequest{Fqdn: "c.example.com"}, w.id, 1)
		w.bound(t, nil, err, "an entry bound again replaces what it held")
	}, withWatchLimits(limits))
}

func TestAReadThatCouldNotLookIsNotBound(t *testing.T) {
	h := newHarness(t, brokenStore{NewMemStore()})
	w := watch(t, h, func() bool { return h.faults() > 0 })
	_, err := h.Client.ResolveHost(t.Context(), bindTo(connect.NewRequest(&manifestsv1.HostRequest{Fqdn: "shop.example.com"}), w.id, 1))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.False(t, boundOf(t, nil, err), "an unreachable store is no answer to cache")
}
