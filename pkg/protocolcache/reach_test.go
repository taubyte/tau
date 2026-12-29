package protocolcache

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
)

// A read with no session and no node found yet waits for one by its node's retry,
// as a client waits for a service nobody serves yet.

// patientWatcher opens its first sessions at once and looks for nodes again only
// after the test is over, so a test counts every look but the first as a read's.
var patientWatcher = WatcherLimits{Sessions: 2, Retry: time.Hour, Misses: 3, Forget: time.Hour, Open: time.Second}

// late is a fleet that finds no node until it has been looked through twice, so a
// read has looked at least once and must look again: then it is given s, if any,
// and closes looked.
type late struct {
	*fleet
	s      *service
	misses atomic.Int32
	looked chan struct{}
}

func (l *late) Found() ([]libp2ppeer.ID, error) {
	ids, err := l.fleet.Found()
	if err != nil && l.misses.Add(1) == 2 {
		if l.s != nil {
			l.fleet.add(l.s)
		}
		close(l.looked)
	}
	return ids, err
}

func TestAReadWaitsForANodeFoundAfterItAsked(t *testing.T) {
	s := newService(t, fastLimits)
	s.set("shop", "v")
	f := &fleet{tr: newTrace(wallClock{}), retry: rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: time.Minute}}
	from := &late{fleet: f, s: s, looked: make(chan struct{})}
	w := NewWatcher[*node](from, patientWatcher)
	t.Cleanup(w.Close)
	c := traced[keyRead](f.tr, w, watchedOnly)
	t.Cleanup(func() { holdsToContract(t, f.tr) })

	v, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.NoError(t, err, "a read gave up on the service before its retry ran out")
	require.Equal(t, "v", v)
}

func TestAReadWithNoNodeGivesUpWhenItsRetryRunsOut(t *testing.T) {
	budget := 300 * time.Millisecond
	w := NewWatcher[*node](&fleet{retry: rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: budget}}, patientWatcher)
	t.Cleanup(w.Close)
	c := NewCache[*node, keyRead, string](w, watchedOnly, absences{})

	began := time.Now()
	_, err := c.Get(t.Context(), keyRead{key: "shop"})
	require.ErrorContains(t, err, "no node runs the service", "the error is the fleet's own, said once the retry ran out")
	require.GreaterOrEqual(t, time.Since(began), budget, "it gave up before its retry ran out")
}

// waiting is a read through a fleet that never finds a node, under a retry that
// outlasts the test, and the channel its error comes back on.
func waiting(ctx context.Context, t *testing.T) (*Watcher[*node], <-chan error) {
	t.Helper()
	from := &late{fleet: &fleet{retry: rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: time.Hour}}, looked: make(chan struct{})}
	w := NewWatcher[*node](from, patientWatcher)
	t.Cleanup(w.Close)
	c := NewCache[*node, keyRead, string](w, watchedOnly, absences{})
	done := make(chan error, 1)
	go func() {
		_, err := c.Get(ctx, keyRead{key: "shop"})
		done <- err
	}()
	<-from.looked
	return w, done
}

func gaveUp(t *testing.T, done <-chan error, why string) {
	t.Helper()
	select {
	case err := <-done:
		require.ErrorContains(t, err, "no node runs the service")
	case <-time.After(10 * time.Second):
		t.Fatal(why)
	}
}

func TestAReadWaitingForANodeStopsWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	_, done := waiting(ctx, t)
	cancel()
	gaveUp(t, done, "a read whose context ended went on waiting for a node")
}

// hinted is a fleet's nodes, found and reached through it, that do not say how long
// a read waits for one.
type hinted struct{ f *fleet }

func (h hinted) Found() ([]libp2ppeer.ID, error)      { return h.f.Found() }
func (h hinted) Dial(id libp2ppeer.ID) (*node, error) { return h.f.Dial(id) }

func TestAReadThroughNodesThatAreNotRetryingFailsAtOnce(t *testing.T) {
	w := NewWatcher[*node](hinted{&fleet{retry: rpc.Retry{For: time.Hour}}}, patientWatcher)
	t.Cleanup(w.Close)
	c := NewCache[*node, keyRead, string](w, watchedOnly, absences{})
	done := make(chan error, 1)
	go func() {
		_, err := c.Get(t.Context(), keyRead{key: "shop"})
		done <- err
	}()
	gaveUp(t, done, "a read waited for nodes that do not say how long to wait")
}

func TestAReadWaitingForANodeStopsWhenItsWatcherCloses(t *testing.T) {
	w, done := waiting(t.Context(), t)
	w.Close()
	gaveUp(t, done, "a read went on waiting for a node after its watcher closed")
}
