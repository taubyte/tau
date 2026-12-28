package protocolcache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// gatedRead is asked, then read from its node only once its gate opens, so a Forget
// can come while it is read.
type gatedRead struct {
	key   string
	tr    *trace
	asked chan Bind
	gate  chan struct{}
}

func (r gatedRead) From(ctx context.Context, n *node, b Bind) (string, bool, error) {
	c := callFrom(ctx)
	r.tr.add(event{kind: asking, cache: c.cache, call: c.call, read: r.key, session: b.session, entry: b.entry})
	r.asked <- b
	select {
	case <-r.gate:
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	v, bound, err := n.read(ctx, r.key, b)
	r.tr.add(event{kind: answered, cache: c.cache, call: c.call, read: r.key, session: b.session, entry: b.entry,
		bound: bound, value: v, err: errText(err)})
	return v, bound, err
}

func (r gatedRead) traceKey() string { return r.key }

// heldOn is whether a live session of w holds entry.
func heldOn(w *Watcher[*node], entry uint64) bool {
	w.mu.Lock()
	sessions := append([]*watchSession[*node](nil), w.live...)
	w.mu.Unlock()
	for _, s := range sessions {
		s.mu.Lock()
		_, ok := s.entries[entry]
		s.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// AN ANSWER FORGOTTEN WHILE IT IS READ is let go where it was bound once it lands:
// before, the node would be told to forget an entry it had not bound yet, and keep it.
func TestAnAnswerForgottenWhileItIsReadIsLetGoWhereItWasBound(t *testing.T) {
	f, w, _ := cached(t, 1, watchedOnly)
	live(t, w, 1)
	f.nodes[0].set("k", "v")
	c := traced[gatedRead](f.tr, w, watchedOnly)
	r := gatedRead{key: "k", tr: f.tr, asked: make(chan Bind, 1), gate: make(chan struct{})}
	got := make(chan error, 1)
	go func() {
		_, err := c.Get(t.Context(), r)
		got <- err
	}()
	b := <-r.asked
	require.NotZero(t, b.entry)

	c.Forget(r)
	require.True(t, heldOn(w, b.entry), "held on its session until it lands")
	close(r.gate)
	require.NoError(t, <-got)
	require.Zero(t, c.Len(), "a forgotten answer is not cached")
	require.False(t, heldOn(w, b.entry), "and let go once it landed")

	srv := f.nodes[0].srv
	require.Eventually(t, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		total := 0
		for _, s := range srv.sessions {
			total += len(s.entries)
		}
		return total == 0
	}, 10*time.Second, 10*time.Millisecond, "and released where it was bound")
}
