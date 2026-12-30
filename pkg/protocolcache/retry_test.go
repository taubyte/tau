package protocolcache

import (
	"errors"
	"sync"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// turningAway is a fleet that refuses its first sessions, or every one for a negative
// count, counting each dial.
type turningAway struct {
	*fleet
	refuse int

	mu    sync.Mutex
	dials int
}

func (r *turningAway) Dial(id libp2ppeer.ID) (*node, error) {
	r.mu.Lock()
	r.dials++
	refused := r.refuse < 0 || r.dials <= r.refuse
	r.mu.Unlock()
	if refused {
		return nil, errors.New("refused")
	}
	return r.fleet.Dial(id)
}

func (r *turningAway) dialled() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dials
}

func turnedAway(t *testing.T, refuse int, retry time.Duration) (*turningAway, *Watcher[*node]) {
	t.Helper()
	r := &turningAway{fleet: &fleet{nodes: []*service{newService(t, fastLimits)}}, refuse: refuse}
	w := NewWatcher[*node](r, WatcherLimits{Sessions: 1, Retry: retry, Misses: 3, Forget: time.Hour, Open: time.Second})
	t.Cleanup(w.Close)
	return r, w
}

// One refused session costs a reader its watch for moments, not for a Retry: here
// half a minute, which nothing waits for.
func TestOneRefusedSessionIsOpenedAgainAtOnce(t *testing.T) {
	r, w := turnedAway(t, 1, 30*time.Second)
	live(t, w, 1)
	require.Equal(t, 2, r.dialled())
}

// A node that refuses every session is passed over twice as long each time, and
// never asked more than once a Retry.
func TestANodeThatKeepsRefusingIsAskedLessAndLessOften(t *testing.T) {
	r, w := turnedAway(t, -1, time.Second)
	require.Zero(t, w.Live())
	time.Sleep(1500 * time.Millisecond)
	// Asked at once, then after 20, 40, 80, 160, 320 and 640ms: the next is a second on.
	require.LessOrEqual(t, r.dialled(), 7)
	require.GreaterOrEqual(t, r.dialled(), 2, "it was asked again")
}
