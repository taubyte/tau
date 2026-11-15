package protocolcache

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	protocolcachev2 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v2"
)

// watching is a raw session on a service node: its id, and what its stream said.
type watching struct {
	id     string
	events chan *protocolcachev2.WatchEvent
}

func watch(t *testing.T, s *service) *watching {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	stream, err := dialNode(s).watch.CallServerStream(ctx, connect.NewRequest(&protocolcachev2.WatchRequest{}))
	require.NoError(t, err)
	require.True(t, stream.Receive(), "the stream opens with its session: %v", stream.Err())
	ready := stream.Msg().GetReady()
	require.NotEmpty(t, ready.GetSession())
	w := &watching{id: ready.GetSession(), events: make(chan *protocolcachev2.WatchEvent, 64)}
	go func() {
		for stream.Receive() {
			w.events <- stream.Msg()
		}
		close(w.events)
	}()
	return w
}

// changed is the next entries the session is told of, skipping beats.
func (w *watching) changed(t *testing.T) []uint64 {
	t.Helper()
	for {
		select {
		case e, ok := <-w.events:
			require.True(t, ok, "the session ended before it was told")
			if c := e.GetChanged(); c != nil {
				return c.GetEntries()
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the session was never told")
		}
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

// readAs reads key on s bound to session and entry, saying whether it was bound.
func readAs(t *testing.T, s *service, key, session string, entry uint64) (string, bool, error) {
	t.Helper()
	return dialNode(s).get(t.Context(), key, Bind{session: session, entry: entry})
}

func TestAMissIsBoundAndItsWriteNamesTheEntry(t *testing.T) {
	s := newService(t, fastLimits)
	w := watch(t, s)
	_, bound, err := readAs(t, s, "h/shop", w.id, 7)
	require.ErrorIs(t, err, errAbsent)
	require.True(t, bound, "an absence is an answer a reader may cache")

	s.set("h/shop", "1")
	require.Equal(t, []uint64{7}, w.changed(t))
	// The binding fired and is released: a second change names nobody.
	s.set("h/shop", "2")
	w.quiet(t, 200*time.Millisecond)
}

func TestAnAnswerIsBoundOnlyToASessionThisNodeHolds(t *testing.T) {
	s := newService(t, fastLimits)
	s.set("h/shop", "1")
	w := watch(t, s)
	v, bound, err := readAs(t, s, "h/shop", w.id, 1)
	require.NoError(t, err)
	require.Equal(t, "1", v)
	require.True(t, bound)

	_, bound, err = readAs(t, s, "h/shop", "", 0)
	require.NoError(t, err)
	require.False(t, bound, "a read naming no session is cached by nobody")
	_, bound, err = readAs(t, s, "h/shop", "not-a-session", 1)
	require.NoError(t, err)
	require.False(t, bound, "nor one naming a session this node does not hold")
	req, err := http.NewRequest(http.MethodGet, s.http.URL+"/read?key=h/shop", nil)
	require.NoError(t, err)
	req.Header.Set(SessionHeader, w.id)
	req.Header.Set(EntryHeader, "not a number")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	require.Empty(t, res.Header.Get(BoundHeader), "nor one whose entry is no number")

	s.set("h/other", "x")
	w.quiet(t, 100*time.Millisecond)
	s.set("/h/shop", "2")
	require.Equal(t, []uint64{1}, w.changed(t), "a key named with its leading slash is the same key")
}

func TestAForgottenEntryIsToldNothing(t *testing.T) {
	s := newService(t, fastLimits)
	w := watch(t, s)
	for _, entry := range []uint64{1, 2} {
		_, bound, _ := readAs(t, s, "h/shop", w.id, entry)
		require.True(t, bound)
	}
	n, err := (&fleet{nodes: []*service{s}}).Dial(s.id)
	require.NoError(t, err)
	require.NoError(t, n.Forget(t.Context(), w.id, []uint64{1}))
	require.NoError(t, n.Forget(t.Context(), "gone", []uint64{2}), "forgetting on a session that is gone is nothing to do")

	s.set("h/shop", "1")
	require.Equal(t, []uint64{2}, w.changed(t))
}

func TestAPrefixReadIsToldOfEveryKeyUnderIt(t *testing.T) {
	s := newService(t, fastLimits)
	w := watch(t, s)
	ss, ok := s.srv.find(w.id)
	require.True(t, ok)
	require.True(t, s.srv.bind(ss, 4, Depends{Prefixes: []string{"m/shop/"}, Keys: []string{"m/shop/r/1"}}))
	require.Equal(t, Depends{Prefixes: []string{"m/shop/"}}, ss.entries[4], "a key its own prefix holds is not held twice")
	require.True(t, s.srv.Watching("/m/shop/r/2"), "a key under a watched prefix is watched")
	require.False(t, s.srv.Watching("m/blog/r/1"))

	s.set("m/blog/r/1", "x")
	w.quiet(t, 100*time.Millisecond)
	s.set("m/shop/r/2", "x")
	require.Equal(t, []uint64{4}, w.changed(t))
	require.False(t, s.srv.Watching("m/shop/r/2"), "a fired binding watches nothing")
}

func TestChangesThatComeTogetherAreToldTogether(t *testing.T) {
	limits := fastLimits
	limits.Batch = 16
	s := newService(t, limits)
	w := watch(t, s)
	for i := range 50 {
		_, bound, _ := readAs(t, s, "k/"+strconv.Itoa(i), w.id, uint64(i))
		require.True(t, bound)
	}
	for i := range 50 {
		s.set("k/"+strconv.Itoa(i), "x")
	}
	var told []uint64
	for len(told) < 50 {
		entries := w.changed(t)
		require.LessOrEqual(t, len(entries), 16, "a message names at most a batch")
		told = append(told, entries...)
	}
	require.Len(t, told, 50)
}

func TestAFullSessionBindsNoMore(t *testing.T) {
	limits := fastLimits
	limits.Entries = 1
	s := newService(t, limits)
	w := watch(t, s)
	_, bound, _ := readAs(t, s, "a", w.id, 1)
	require.True(t, bound)
	_, bound, _ = readAs(t, s, "b", w.id, 2)
	require.False(t, bound, "past its limit an answer comes back, cached by nobody")
	_, bound, _ = readAs(t, s, "c", w.id, 1)
	require.True(t, bound, "an entry bound again replaces what it held")
}

func TestAReadThatCouldNotLookIsNotBound(t *testing.T) {
	s := newService(t, fastLimits)
	s.down = true
	w := watch(t, s)
	_, bound, err := readAs(t, s, "h/shop", w.id, 1)
	require.ErrorIs(t, err, errDown)
	require.False(t, bound, "an unreachable store is no answer to cache")
	ss, ok := s.srv.find(w.id)
	require.True(t, ok)
	require.Zero(t, s.srv.bound(ss))
}

func TestAReadWhoseKeysKeepMovingIsNotBound(t *testing.T) {
	srv := NewServer(fastLimits, nil)
	t.Cleanup(srv.Close)
	ss := srv.open()
	h := http.Header{}
	Bind{session: ss.id, entry: 1}.On(h)
	n := 0
	v, bound, err := Bound(srv, h, func() (int, Depends, error) {
		n++
		return n, Depends{Keys: []string{"k/" + strconv.Itoa(n)}}, nil
	})
	require.NoError(t, err)
	require.False(t, bound, "a read that touched something new every time is answered unbound")
	require.Equal(t, 4, v, "and read once more, unbound")
	require.Zero(t, srv.bound(ss))
}

func TestAQuietSessionBeats(t *testing.T) {
	s := newService(t, fastLimits)
	w := watch(t, s)
	select {
	case e := <-w.events:
		require.NotNil(t, e.GetBeat())
	case <-time.After(5 * time.Second):
		t.Fatal("a quiet session never beat")
	}
}

func TestAChangeThatCannotBeQueuedDropsEverySession(t *testing.T) {
	srv := NewServer(Limits{Entries: 8, Beat: time.Hour, Flush: time.Millisecond, Batch: 8, Queue: 1}, nil)
	t.Cleanup(srv.Close)
	a, b := srv.open(), srv.open()
	require.True(t, srv.bind(a, 1, Depends{Keys: []string{"h/a"}}))
	require.True(t, srv.bind(b, 1, Depends{Prefixes: []string{"m/shop/prod/"}}))

	srv.lost.Store(true)
	srv.Changed("h/other")
	for _, ss := range []*session{a, b} {
		select {
		case <-ss.gone:
		case <-time.After(5 * time.Second):
			t.Fatal("a session survived a lost change")
		}
	}
	require.False(t, srv.bind(a, 2, Depends{Keys: []string{"h/a"}}), "and binds nothing after")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Empty(t, srv.keys)
	require.Empty(t, srv.prefixes)
}

func TestAClosedServerEndsItsSessions(t *testing.T) {
	s := newService(t, fastLimits)
	w := watch(t, s)
	s.srv.Close()
	for range w.events {
	}
	_, ok := s.srv.find(w.id)
	require.False(t, ok, "a session outlived its server")
}

func TestABoundAbsenceIsMarkedOnTheRefusal(t *testing.T) {
	err := Marked(connect.NewError(connect.CodeNotFound, errAbsent), true)
	require.True(t, WasBound(nil, err))
	require.False(t, WasBound(nil, Marked(connect.NewError(connect.CodeNotFound, errAbsent), false)))
	require.False(t, WasBound(nil, Marked(errAbsent, true)), "an error that carries no metadata carries no mark")
	res := MarkedResponse(connect.NewResponse(&protocolcachev2.ForgetResponse{}), true)
	require.True(t, WasBound(res.Header(), nil))
}
