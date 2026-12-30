package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

// wallClock is the time as it passes.
type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

func TestAnExpiredEntryIsForgottenRatherThanCounted(t *testing.T) {
	moving := &testClock{at: time.Unix(0, 0)}
	c := newCache[int](2, time.Minute, moving)
	c.mu.Lock()
	c.storeLocked("a", 1)
	c.mu.Unlock()

	// Expiry drops the entry AND its slot, so the map does not hold a key it no
	// longer answers with.
	moving.advance(time.Minute)
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.loadLocked("a")
	require.False(t, ok)
	require.Empty(t, c.order)
	require.Empty(t, c.items)
}

func TestARotatedSecretIsBelievedAtItsFirstDelivery(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		// A RELINK THROUGH ANOTHER FORGE NODE changes the secret, and nothing here is told.
		h.secret("old")

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "old"})).Code)
		h.lookedUp(t, faulted, 1)

		h.secret("new")

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "new"})).Code)
		h.lookedUp(t, faulted, 2, "the remembered hook refused it, so it was asked for once more")

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "new"})).Code)
		h.lookedUp(t, faulted, 2, "and the answer replaced the remembered one")

		w := h.answer(t, webhookRequest(webhookOpts{signature: "old"}))
		require.Equal(t, http.StatusNotFound, w.Code)
		pushed := h.pushed()
		require.GreaterOrEqual(t, len(pushed), 3)
		if !faulted() {
			require.Len(t, pushed, 3)
		}
	})
}

func TestARefusedDeliveryCostsAtMostOneLookup(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		// Cold: one lookup, refused, not re-asked.
		require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
		h.lookedUp(t, faulted, 1)

		// Remembered now (the lookup succeeded): each forged delivery re-asks once.
		for i := range 3 {
			require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
			h.lookedUp(t, faulted, 2+i)
		}
	})
}

func TestOnlyAnUnverifiedDeliveryReasks(t *testing.T) {
	for _, err := range []error{ErrMalformed, ErrNotAPush, ErrRefDeleted, errors.New("no driver")} {
		t.Run(err.Error(), func(t *testing.T) {
			untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
				require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
				h.deliveries.verify = func(Hook, http.Header, []byte) (Push, error) { return Push{}, err }
				h.answer(t, webhookRequest(webhookOpts{}))
				h.lookedUp(t, faulted, 1)
			})
		})
	}
}

func TestAReaskThatFindsNothingEvicts(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)

		h.secret("")
		require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
		h.lookedUp(t, faulted, 2)

		require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{})).Code)
		h.lookedUp(t, faulted, 3)
	})
}

func TestAReaskThatFailsKeepsTheEntryAndItsExpiry(t *testing.T) {
	untilIntact(t, with(Config{SecretCacheTTL: time.Minute}), func(t *testing.T, h *harness, faulted func() bool) {
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)

		// AUTH STAYS DOWN TO THE END, so a push it answers Accepted was answered from the
		// entry and one answered Unavailable asked auth. How many asks auth saw is no
		// measure: a read auth answers Unavailable is asked again within its bound.
		h.links.FailOn(authmock.AskLinks, authDown)
		h.clock.advance(30 * time.Second)
		require.Equal(t, http.StatusServiceUnavailable, h.do(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
		require.GreaterOrEqual(t, h.lookups(), 2, "the reask asked auth")

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code, "still remembered")

		h.clock.advance(30 * time.Second)
		require.Equal(t, http.StatusServiceUnavailable, h.do(t, webhookRequest(webhookOpts{})).Code, "and expired when it always would have")
	})
}

func TestAHookWithNoSecretIsTheOperatorsAndNotRemembered(t *testing.T) {
	// AUTH HANDS NO SUCH HOOK, keeping no repository with no secret in one; the door
	// still refuses one rather than skipping the MAC.
	h := newHarness(t, Config{})
	hooks := h.hooked(Hook{Repositories: []HookRepository{{Key: testRepoKey, Proven: true}}})
	require.Equal(t, http.StatusInternalServerError, h.do(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
	require.Equal(t, http.StatusInternalServerError, h.do(t, webhookRequest(webhookOpts{})).Code)
	require.Equal(t, 2, hooks.asked(), "and not remembered")
	require.Empty(t, h.pushed())
}

func TestAnAbsentHookAndABadSignatureAreOneAnswer(t *testing.T) {
	h := newHarness(t, Config{})
	absentW := h.answer(t, webhookRequest(webhookOpts{project: "nobody-linked-this"}))
	forgedW := h.answer(t, webhookRequest(webhookOpts{signature: "forged"}))

	require.Equal(t, http.StatusNotFound, absentW.Code)
	require.Equal(t, absentW.Code, forgedW.Code)
	require.Equal(t, bodyOf(t, absentW), bodyOf(t, forgedW))
	require.Equal(t, absentW.Header(), forgedW.Header())
}

func TestTheRateLimitsPrecedeEveryLookup(t *testing.T) {
	untilIntact(t, with(Config{HookRate: Rate{Burst: 2, Per: time.Minute}}), func(t *testing.T, h *harness, faulted func() bool) {
		answered(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})), faulted)
		answered(t, http.StatusNotFound, h.do(t, webhookRequest(webhookOpts{signature: "forged"})), faulted)
		h.lookedUp(t, faulted, 2)

		before := h.lookups()
		require.Equal(t, http.StatusTooManyRequests, h.do(t, webhookRequest(webhookOpts{signature: "forged"})).Code)
		require.Equal(t, before, h.lookups())
	})
}

// gatedFetch blocks each call until the test releases it with an answer.
type gatedFetch struct {
	mu      sync.Mutex
	calls   int
	started chan int
	answers map[int]chan Hook
}

func newGatedFetch() *gatedFetch {
	return &gatedFetch{started: make(chan int, 16), answers: map[int]chan Hook{}}
}

func (g *gatedFetch) answer(n int) chan Hook {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.answers[n] == nil {
		g.answers[n] = make(chan Hook, 1)
	}
	return g.answers[n]
}

func (g *gatedFetch) Hook(context.Context, string) (Hook, error) {
	g.mu.Lock()
	g.calls++
	n := g.calls
	g.mu.Unlock()
	g.started <- n
	return <-g.answer(n), nil
}

func TestConcurrentLookupsShareOneFetch(t *testing.T) {
	g := newGatedFetch()
	c := newHookCache(Config{SecretCacheMax: 8, SecretCacheTTL: time.Minute, CallTimeout: time.Minute}, wallClock{}, g)

	var wg sync.WaitGroup
	results := make(chan hookLookup, 4)
	for range 4 {
		wg.Go(func() {
			look, err := c.get(t.Context(), testProject)
			require.NoError(t, err)
			results <- look
		})
	}
	require.Equal(t, 1, <-g.started)
	// A waiter arriving after the flight lands is answered by the cache, so
	// one fetch holds however the goroutines are scheduled.
	g.answer(1) <- hookWith("s")
	wg.Wait()
	close(results)

	for look := range results {
		require.Equal(t, "s", string(look.hook.Repositories[0].Secret))
	}
	require.Equal(t, 1, g.calls)

	look, err := c.get(t.Context(), testProject)
	require.NoError(t, err)
	require.True(t, look.cached)
}

func TestAnOlderFetchCannotOverwriteANewerOne(t *testing.T) {
	g := newGatedFetch()
	c := newHookCache(Config{SecretCacheMax: 8, SecretCacheTTL: time.Minute, CallTimeout: time.Minute}, wallClock{}, g)

	older := make(chan hookLookup, 1)
	go func() {
		look, err := c.get(t.Context(), testProject)
		require.NoError(t, err)
		older <- look
	}()
	require.Equal(t, 1, <-g.started)

	// A refresh doubting an answer at or after the older fetch's ticket does
	// not join it; it starts its own.
	newer := make(chan hookLookup, 1)
	go func() {
		look, err := c.refresh(t.Context(), testProject, 1)
		require.NoError(t, err)
		newer <- look
	}()
	require.Equal(t, 2, <-g.started)

	g.answer(2) <- hookWith("new")
	require.Equal(t, "new", string((<-newer).hook.Repositories[0].Secret))
	g.answer(1) <- hookWith("old")
	require.Equal(t, "old", string((<-older).hook.Repositories[0].Secret), "its own caller still gets its answer")

	look, err := c.get(t.Context(), testProject)
	require.NoError(t, err)
	require.True(t, look.cached)
	require.Equal(t, "new", string(look.hook.Repositories[0].Secret))
}

func TestARefreshJoinsANewerFetch(t *testing.T) {
	g := newGatedFetch()
	c := newHookCache(Config{SecretCacheMax: 8, SecretCacheTTL: time.Minute, CallTimeout: time.Minute}, wallClock{}, g)

	first := make(chan hookLookup, 1)
	go func() {
		look, err := c.get(t.Context(), testProject)
		require.NoError(t, err)
		first <- look
	}()
	require.Equal(t, 1, <-g.started)

	joined := make(chan hookLookup, 1)
	go func() {
		look, err := c.refresh(t.Context(), testProject, 0)
		require.NoError(t, err)
		joined <- look
	}()
	// The refresh must have joined before the flight lands for this to
	// prove anything; give it the moment it needs to reach the lock.
	time.Sleep(20 * time.Millisecond)
	g.answer(1) <- hookWith("s")
	<-first
	<-joined
	require.Equal(t, 1, g.calls)
}

func TestADropDetachesTheFetchInFlight(t *testing.T) {
	g := newGatedFetch()
	c := newHookCache(Config{SecretCacheMax: 8, SecretCacheTTL: time.Minute, CallTimeout: time.Minute}, wallClock{}, g)

	done := make(chan struct{})
	go func() {
		c.get(t.Context(), testProject)
		close(done)
	}()
	<-g.started
	c.drop(testProject)
	g.answer(1) <- hookWith("before-the-drop")
	<-done

	go func() { g.answer(2) <- hookWith("after") }()
	look, err := c.get(t.Context(), testProject)
	require.NoError(t, err)
	require.False(t, look.cached)
	require.Equal(t, "after", string(look.hook.Repositories[0].Secret))
}

func TestAWaiterThatGivesUpDoesNotCancelTheFetch(t *testing.T) {
	g := newGatedFetch()
	c := newHookCache(Config{SecretCacheMax: 8, SecretCacheTTL: time.Minute, CallTimeout: time.Minute}, wallClock{}, g)

	ctx, cancel := context.WithCancel(t.Context())
	errc := make(chan error, 1)
	go func() {
		_, err := c.get(ctx, testProject)
		errc <- err
	}()
	<-g.started
	cancel()
	require.ErrorIs(t, <-errc, context.Canceled)

	g.answer(1) <- hookWith("s")
	require.Eventually(t, func() bool {
		look, err := c.get(t.Context(), testProject)
		return err == nil && look.cached
	}, time.Second, time.Millisecond)
}

func TestAHookIsBelievedForOneTTLAndNoLonger(t *testing.T) {
	untilIntact(t, with(Config{SecretCacheTTL: time.Minute}), func(t *testing.T, h *harness, faulted func() bool) {
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		h.lookedUp(t, faulted, 1)

		// A rotated secret takes effect within the TTL and not before, which is
		// what makes the TTL short.
		h.clock.advance(time.Minute)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		h.lookedUp(t, faulted, 2)
	})
}

func TestAMissIsNotRemembered(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		h.links.Unlink(testProject, testRepoKey)

		for range 3 {
			require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{})).Code)
		}
		h.lookedUp(t, faulted, 3)

		h.links.Link(testProject, testRepoKey)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
	})
}

func TestAFailureToReachAuthIsNotRemembered(t *testing.T) {
	for _, err := range []error{
		connect.NewError(connect.CodeUnavailable, errors.New("no peer answered")),
		connect.NewError(connect.CodeDeadlineExceeded, errors.New("timed out")),
		connect.NewError(connect.CodeInternal, errors.New("boom")),
		errors.New("a plain error"),
	} {
		t.Run(connect.CodeOf(err).String(), func(t *testing.T) {
			untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
				h.links.FailOn(authmock.AskLinks, err)

				// Each push asks auth afresh. A read auth answered Unavailable is asked
				// again within its bound, so a push may ask more than once; one the
				// network failed before auth may ask none, and the run is made again.
				for range 3 {
					before := h.lookups()
					require.Equal(t, http.StatusServiceUnavailable, h.do(t, webhookRequest(webhookOpts{})).Code)
					if !faulted() {
						require.Greater(t, h.lookups(), before, "a push answered from a failure remembered")
					}
				}
			})
		})
	}

	// And once auth answers, the next push works — no stale refusal in the way.
	h := newHarness(t, Config{})
	h.links.FailOn(authmock.AskLinks, authDown)

	require.Equal(t, http.StatusServiceUnavailable, h.do(t, webhookRequest(webhookOpts{})).Code)
	h.links.FailOn(authmock.AskLinks, nil)
	require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
}

func TestTheCacheHasACeiling(t *testing.T) {
	cfg := Config{
		SecretCacheMax: 4,
		WebhookRate:    Rate{Burst: 1000, Per: time.Minute},
		HookRate:       Rate{Burst: 1000, Per: time.Minute},
	}
	untilIntact(t, with(cfg), func(t *testing.T, h *harness, faulted func() bool) {
		for i := range 8 {
			project := fmt.Sprintf("hook-%d", i)
			h.links.Link(project, testRepoKey)
			keep(h.links, project, testRepoKey, testSecret)
		}

		for i := range 8 {
			require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{project: fmt.Sprintf("hook-%d", i)})).Code)
		}
		h.lookedUp(t, faulted, 8)

		// The last four are still remembered; the first four are not.
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{project: "hook-7"})).Code)
		h.lookedUp(t, faulted, 8)

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{project: "hook-0"})).Code)
		h.lookedUp(t, faulted, 9)
	})
}

func TestAbsentNamesTheAnswersThatDeny(t *testing.T) {
	for code, want := range map[connect.Code]bool{
		connect.CodeNotFound:           true,
		connect.CodeInvalidArgument:    true,
		connect.CodeFailedPrecondition: true,
		connect.CodePermissionDenied:   true,
		connect.CodeUnavailable:        false,
		connect.CodeDeadlineExceeded:   false,
		connect.CodeResourceExhausted:  false,
		connect.CodeInternal:           false,
		connect.CodeUnauthenticated:    false,
	} {
		require.Equal(t, want, absent(connect.NewError(code, errors.New("x"))), code.String())
	}
	require.True(t, absent(ErrNoHook))
	require.False(t, absent(errors.New("not a connect error")))
}

func TestAReplacedHookSecretVerifiesForTheGraceOnly(t *testing.T) {
	untilIntact(t, with(Config{HookSecretGrace: 10 * time.Minute, SecretCacheTTL: time.Hour}), func(t *testing.T, h *harness, faulted func() bool) {
		replaced := h.clock.Now()
		h.links.KeepHookSecret(testProject, testRepoKey, &authv1.LinkHookSecret{
			Secret: []byte("new"), Previous: []byte("old"), ReplacedAt: replaced.UnixNano(),
		})

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "old"})).Code)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "new"})).Code)
		require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "older"})).Code,
			"a secret the previous one replaced is not accepted")

		h.clock.advance(9 * time.Minute)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "old"})).Code)

		h.clock.advance(time.Minute)
		require.Equal(t, http.StatusNotFound, h.answer(t, webhookRequest(webhookOpts{signature: "old"})).Code)
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{signature: "new"})).Code)
		pushed := h.pushed()
		require.GreaterOrEqual(t, len(pushed), 4)
		if !faulted() {
			require.Len(t, pushed, 4)
		}
	})
}
