package forge

import (
	"context"
	"errors"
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

func (h *harness) waitEnqueued(t *testing.T, want plmtest.Push) {
	t.Helper()
	require.Eventually(t, func() bool {
		for _, e := range h.pushed() {
			if e == want {
				return true
			}
		}
		return false
	}, 10*time.Second, 5*time.Millisecond, "never enqueued %+v; enqueued %+v", want, h.pushed())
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

func TestAStreamedPushIsHandedOnAndAMissedOneIsFoundOnReconnect(t *testing.T) {
	f := newFakeStreams()
	f.set(streamRepo,
		Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA},
		Push{Repository: streamRepo, Ref: "refs/heads/dev", Commit: headA})
	f.headsErr["review.example/acme/broken"] = errors.New("forbidden")
	links := authmock.NewLinks()
	links.Link("p1", "review.example/acme/broken", streamRepo, "github.com/acme/app")
	links.Link("p2", "Review.Example/acme/app")
	links.Pending("p3", "review.example/acme/pending")
	h := newHarnessOver(t, Config{StreamBackoff: time.Millisecond, StreamResync: time.Hour}, links)
	h.queue.Builds("refs/heads/main")
	h.door.streams = f
	h.run(t.Context())
	t.Cleanup(h.stop)

	// THE FIRST SUBSCRIPTION COMPARES HEADS of every proven repository on the host:
	// both branches are handed to plm, which builds main; another host's repository
	// is not this stream's, and a pending link's is no one's.
	emit := <-f.connected
	h.waitEnqueued(t, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA})
	h.waitEnqueued(t, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/dev", Commit: headA})
	require.Eventually(t, func() bool {
		return strings.Contains(h.logs.joined(), "reading the heads of review.example/acme/broken")
	}, 5*time.Second, 5*time.Millisecond)
	// plm's refusal is logged once its answer crosses back.
	require.Eventually(t, func() bool {
		return strings.Contains(h.logs.joined(), "refs/heads/dev is not a ref this cloud builds")
	}, 5*time.Second, 5*time.Millisecond)

	// A push on the stream goes the webhook's way.
	emit(Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headB}, nil)
	h.waitEnqueued(t, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headB})
	emit(Push{}, errors.New("a claim for another host"))
	require.Contains(t, h.logs.joined(), "refused a claim: a claim for another host")

	// A PUSH WHILE THE STREAM IS DOWN IS ON NO STREAM, and is found by comparing heads
	// once it is back.
	f.set(streamRepo, Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headC})
	f.drop <- struct{}{}
	<-f.connected
	h.waitEnqueued(t, plmtest.Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headC})
	require.Contains(t, h.logs.joined(), "connection reset; subscribing again")

	for _, e := range h.pushed() {
		require.Equal(t, streamRepo, e.Repository)
	}

	// stop ends the subscription and waits for it.
	h.stop()
	subs, _ := f.count()
	require.Equal(t, 2, subs)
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
	f := newFakeStreams()
	f.fail = errors.New("connection refused")
	links := authmock.NewLinks()
	links.Fail(errors.New("auth down"))
	h := streaming(t, f, links, Config{StreamBackoff: time.Millisecond, StreamBackoffMax: 4 * time.Millisecond})
	require.Eventually(t, func() bool { subs, _ := f.count(); return subs >= 5 }, 10*time.Second, time.Millisecond)
	logged := h.logs.joined()
	require.Contains(t, logged, "subscribing again in 1ms")
	require.Contains(t, logged, "subscribing again in 4ms")
	require.NotContains(t, logged, "subscribing again in 8ms", "the backoff is capped")

	// A failing link list is logged and does not end the subscription.
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
	<-f.connected
	require.Eventually(t, func() bool {
		logged := h.logs.joined()
		return strings.Contains(logged, "listing proven repositories:") && strings.Contains(logged, "auth down")
	}, 5*time.Second, time.Millisecond)
}

func TestAStreamedPushPLMRefusesIsLogged(t *testing.T) {
	f := newFakeStreams()
	h := newHarnessOver(t, Config{StreamResync: time.Hour}, authmock.NewLinks())
	h.queue.Fail(errors.New("belongs to no project"))
	h.door.streams = f
	h.run(t.Context())
	t.Cleanup(h.stop)
	emit := <-f.connected
	emit(Push{Repository: streamRepo, Ref: "refs/heads/main", Commit: headA}, nil)
	require.Eventually(t, func() bool { return strings.Contains(h.logs.joined(), "belongs to no project") }, 5*time.Second, time.Millisecond)
}

func TestNoFeedIsNothingFollowed(t *testing.T) {
	h := newHarness(t, Config{})
	h.run(t.Context())
	h.stop()
}
