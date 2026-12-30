package forge

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/plm/plmtest"
)

const (
	streamHost = "review.example"
	streamRepo = "review.example/acme/app"
	headA      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	headB      = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	headC      = "cccccccccccccccccccccccccccccccccccccccc"
)

// fakeStreams is a git host's feed a test drives: each subscription hands the test
// its emit, and lasts until the test drops it or its context ends.
type fakeStreams struct {
	mu       sync.Mutex
	heads    map[string][]Push
	headsErr map[string]error
	reads    int
	subs     int
	fail     error // a subscription that is never accepted

	connected chan func(Push, error)
	drop      chan struct{}
}

func newFakeStreams() *fakeStreams {
	return &fakeStreams{
		heads:     map[string][]Push{},
		headsErr:  map[string]error{},
		connected: make(chan func(Push, error), 4),
		drop:      make(chan struct{}),
	}
}

func (f *fakeStreams) Hosts() []string { return []string{streamHost} }

func (f *fakeStreams) Stream(ctx context.Context, host string, ready func(), emit func(Push, error)) error {
	f.mu.Lock()
	f.subs++
	fail := f.fail
	f.mu.Unlock()
	if host != streamHost {
		return errors.New("wrong host")
	}
	if fail != nil {
		return fail
	}
	ready()
	f.connected <- emit
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.drop:
		return errors.New("connection reset")
	}
}

func (f *fakeStreams) Heads(_ context.Context, repository string) ([]Push, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.heads[repository], f.headsErr[repository]
}

func (f *fakeStreams) set(repository string, heads ...Push) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heads[repository] = heads
}

func (f *fakeStreams) count() (subs, reads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.subs, f.reads
}

// enqueued waits until plm was handed want, or the network has faulted the run, and
// says whether it was handed: a push the network lost on its way to plm is on no
// stream, and is handed again only when heads are next compared.
func (h *harness) enqueued(t *testing.T, faulted func() bool, want plmtest.Push) bool {
	t.Helper()
	handed := func() bool { return slices.Contains(h.pushed(), want) }
	require.Eventually(t, func() bool { return handed() || faulted() }, 10*time.Second, 5*time.Millisecond,
		"never enqueued %+v; enqueued %+v", want, h.pushed())
	return handed()
}

// streaming is a harness running with f, with links as the links auth keeps.
func streaming(t *testing.T, f *fakeStreams, links *authmock.Links, cfg Config) *harness {
	t.Helper()
	h := newHarnessOver(t, cfg, links)
	h.door.streams = f
	h.run(t.Context())
	t.Cleanup(h.stop)
	return h
}

// following is a fresh harness of cfg over the links links makes, for untilIntact.
func following(cfg Config, links func() *authmock.Links) func(t *testing.T) *harness {
	return func(t *testing.T) *harness { return newHarnessOver(t, cfg, links()) }
}

func TestAStreamedPushIsHandedOnAndAMissedOneIsFoundOnReconnect(t *testing.T) {
	links := func() *authmock.Links {
		links := authmock.NewLinks()
		links.Link("p1", "review.example/acme/broken", streamRepo, "github.com/acme/app")
		links.Link("p2", "Review.Example/acme/app")
		links.Pending("p3", "review.example/acme/pending")
		return links
	}
	cfg := Config{StreamBackoff: time.Millisecond, StreamResync: time.Hour}
	untilIntact(t, following(cfg, links), func(t *testing.T, h *harness, faulted func() bool) {
		f := newFakeStreams()
		f.set(streamRepo,
			Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA},
			Push{Repository: streamRepo, Ref: "refs/heads/dev", Commit: headA})
		f.headsErr["review.example/acme/broken"] = errors.New("forbidden")
		h.door.streams = f
		h.run(t.Context())
		t.Cleanup(h.stop)
		// Another host's repository is not this stream's, and a pending link's is no
		// one's, on a run the network faulted as on any.
		defer func() {
			for _, e := range h.pushed() {
				require.Equal(t, streamRepo, e.Repository)
			}
		}()

		// THE FIRST SUBSCRIPTION COMPARES HEADS of every proven repository on the host:
		// both branches are handed to plm, whose plan of each reads what it feeds.
		emit := <-f.connected
		if !h.enqueued(t, faulted, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA}) ||
			!h.enqueued(t, faulted, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/dev", Commit: headA}) {
			return
		}
		require.Eventually(t, func() bool {
			return strings.Contains(h.logs.joined(), "reading the heads of review.example/acme/broken")
		}, 5*time.Second, 5*time.Millisecond)

		// A push on the stream goes the webhook's way.
		emit(Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headB}, nil)
		if !h.enqueued(t, faulted, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headB}) {
			return
		}
		emit(Push{}, errors.New("a claim for another host"))
		require.Contains(t, h.logs.joined(), "refused a claim: a claim for another host")

		// A PUSH WHILE THE STREAM IS DOWN IS ON NO STREAM, and is found by comparing heads
		// once it is back.
		f.set(streamRepo, Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headC})
		f.drop <- struct{}{}
		<-f.connected
		if !h.enqueued(t, faulted, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headC}) {
			return
		}
		require.Contains(t, h.logs.joined(), "connection reset; subscribing again")

		// stop ends the subscription and waits for it.
		h.stop()
		subs, _ := f.count()
		require.Equal(t, 2, subs)
	})
}

func TestAConnectedStreamComparesHeadsAgainPeriodically(t *testing.T) {
	f := newFakeStreams()
	f.set(streamRepo, Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA})
	links := authmock.NewLinks()
	links.Link("p1", streamRepo)
	streaming(t, f, links, Config{StreamResync: 5 * time.Millisecond})
	<-f.connected
	require.Eventually(t, func() bool { _, reads := f.count(); return reads >= 3 }, 10*time.Second, 5*time.Millisecond)
}

func TestAStreamThatNeverConnectsBacksOff(t *testing.T) {
	links := func() *authmock.Links {
		links := authmock.NewLinks()
		links.Fail(errors.New("auth down"))
		return links
	}
	cfg := Config{StreamBackoff: time.Millisecond, StreamBackoffMax: 4 * time.Millisecond}
	untilIntact(t, following(cfg, links), func(t *testing.T, h *harness, faulted func() bool) {
		f := newFakeStreams()
		f.fail = errors.New("connection refused")
		h.door.streams = f
		h.run(t.Context())
		t.Cleanup(h.stop)
		require.Eventually(t, func() bool { subs, _ := f.count(); return subs >= 5 }, 10*time.Second, time.Millisecond)
		logged := h.logs.joined()
		require.Contains(t, logged, "subscribing again in 1ms")
		require.Contains(t, logged, "subscribing again in 4ms")
		require.NotContains(t, logged, "subscribing again in 8ms", "the backoff is capped")

		// A failing link list is logged and does not end the subscription. One the
		// network lost is logged too, and listed again only at the next comparison.
		f.mu.Lock()
		f.fail = nil
		f.mu.Unlock()
		<-f.connected
		told := func() bool {
			logged := h.logs.joined()
			return strings.Contains(logged, "listing proven repositories:") && strings.Contains(logged, "auth down")
		}
		require.Eventually(t, func() bool { return told() || faulted() }, 5*time.Second, time.Millisecond)
	})
}

func TestAStreamedPushPLMRefusesIsLogged(t *testing.T) {
	untilIntact(t, following(Config{StreamResync: time.Hour}, authmock.NewLinks), func(t *testing.T, h *harness, faulted func() bool) {
		f := newFakeStreams()
		h.queue.Fail(errors.New("belongs to no project"))
		h.door.streams = f
		h.run(t.Context())
		t.Cleanup(h.stop)
		emit := <-f.connected
		emit(Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA}, nil)
		require.Eventually(t, func() bool { return strings.Contains(h.logs.joined(), "belongs to no project") || faulted() },
			5*time.Second, time.Millisecond)
	})
}

func TestNoFeedIsNothingFollowed(t *testing.T) {
	h := newHarness(t, Config{})
	h.run(t.Context())
	h.stop()
}
