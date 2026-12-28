package protocolcache

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// racingRead is asked before any session is live and answered, absent, the moment
// the first session's Ready arrives: as close as a read can come back to a session
// going live.
type racingRead struct {
	key string
	tr  *trace
}

func (r racingRead) From(ctx context.Context, n *node, b Bind) (string, bool, error) {
	c := callFrom(ctx)
	r.tr.add(event{kind: asking, cache: c.cache, call: c.call, read: r.key, session: b.session, entry: b.entry})
	select {
	case <-r.tr.readied:
	case <-ctx.Done():
		return "", false, ctx.Err()
	}
	r.tr.add(event{kind: answered, cache: c.cache, call: c.call, read: r.key, session: b.session, entry: b.entry, err: errAbsent.Error()})
	return "", false, errAbsent
}

func (r racingRead) traceKey() string { return r.key }

// AN UNWATCHED ANSWER COMING BACK AS A SESSION GOES LIVE is told to the reader,
// whichever of the two sees the other first.
func TestAReaderIsToldOfAnAnswerComingBackAsASessionGoesLive(t *testing.T) {
	srv := newService(t, fastLimits)
	for range 200 {
		f := &fleet{nodes: []*service{srv}, tr: newTrace(wallClock{})}
		w := NewWatcher[*node](f, fastWatcher)
		c := traced[racingRead](f.tr, w, watchedOnly)
		_, err := c.Get(t.Context(), racingRead{key: "k", tr: f.tr})
		require.ErrorIs(t, err, errAbsent)
		require.Eventually(t, func() bool {
			events, _ := f.tr.snapshot()
			return slices.ContainsFunc(events, func(e event) bool { return e.kind == counted })
		}, 10*time.Second, time.Millisecond)
		holdsToContract(t, f.tr)
		w.Close()
		if t.Failed() {
			return
		}
	}
}
