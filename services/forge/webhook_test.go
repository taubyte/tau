package forge

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
)

func TestAVerifiedPushIsQueuedAndTheCallerIsToldNothing(t *testing.T) {
	h := newHarness(t, Config{})

	w := h.do(t, webhookRequest(webhookOpts{}))

	require.Equal(t, http.StatusAccepted, w.Code)
	require.Empty(t, bodyOf(t, w))
	require.Equal(t, []enqueued{{testRepoKey, "refs/heads/main", testSHA}}, h.queue.enqueues())
	// The id is logged, where an operator tracing a delivery can find it.
	require.Contains(t, h.logs.joined(), testJobID)
}

func TestEachAnswerAboutADeliveryHasItsOwnStatus(t *testing.T) {
	type testCase struct {
		name   string
		err    error
		status int
		says   string
	}
	for _, tc := range []testCase{
		{"not genuine", fmt.Errorf("%w: signature", ErrUnverified), http.StatusNotFound, ""},
		{"a ping", ErrNotAPush, http.StatusAccepted, "not a push event"},
		{"a deleted branch", ErrRefDeleted, http.StatusAccepted, "ref deleted"},
		{"genuine and unreadable", fmt.Errorf("%w: no repository", ErrMalformed), http.StatusBadRequest, ""},
		{"a hook this cloud cannot check", errors.New("no driver for host"), http.StatusInternalServerError, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.deliveries.verify = func(Hook, http.Header, []byte) (Push, error) { return Push{Repository: testRepoKey}, tc.err }

			w := h.do(t, webhookRequest(webhookOpts{}))

			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.says, w.Header().Get("X-Build-Ignored"))
			require.Empty(t, h.queue.enqueues())
		})
	}
}

func TestWhatIsQueuedIsWhatWasVerified(t *testing.T) {
	h := newHarness(t, Config{})
	h.deliveries.verify = func(Hook, http.Header, []byte) (Push, error) {
		return Push{Repository: "gitlab.example.com/group/sub/pay", Ref: "refs/heads/main", Commit: testSHA}, nil
	}

	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	require.Equal(t, []enqueued{{"gitlab.example.com/group/sub/pay", "refs/heads/main", testSHA}}, h.queue.enqueues())
}

// WHICH PUSHES BUILD IS PLM'S: a ref it does not build reaches it, and is
// refused there.
func TestEveryVerifiedPushIsHandedToPLMWhateverItsRef(t *testing.T) {
	h := newHarness(t, Config{})
	h.queue.enqueue = func(_, ref, _ string) (string, error) {
		return "", connect.NewError(connect.CodeFailedPrecondition, errors.New(ref+" is not a ref this cloud builds"))
	}

	w := h.do(t, webhookRequest(webhookOpts{body: pushBody("refs/heads/feature/x", testSHA)}))

	require.Equal(t, http.StatusAccepted, w.Code, "a genuine push nothing builds is not redelivered")
	require.Equal(t, "not built here", w.Header().Get("X-Build-Ignored"))
	require.Equal(t, []enqueued{{testRepoKey, "refs/heads/feature/x", testSHA}}, h.queue.enqueues())
	require.Contains(t, h.logs.joined(), "is not a ref this cloud builds")
}

func TestAQueryParameterCannotChooseTheHook(t *testing.T) {
	h := newHarness(t, Config{})
	asked := []string{}
	h.hooks.get = func(project string) (Hook, error) {
		asked = append(asked, project)
		return Hook{}, ErrNoHook
	}

	r := webhookRequest(webhookOpts{})
	r.URL.RawQuery = "projectId=forged"
	w := h.do(t, r)

	require.Equal(t, http.StatusNotFound, w.Code)
	require.Equal(t, []string{testProject}, asked)
}

func TestAnEmptySecretIsAFailureAndNeverASkippedMAC(t *testing.T) {
	h := newHarness(t, Config{})
	h.hooks.get = func(project string) (Hook, error) {
		return Hook{Project: project, Repositories: []HookRepository{{Key: testRepoKey}}}, nil
	}

	w := h.do(t, webhookRequest(webhookOpts{omitSig: true}))

	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Empty(t, h.queue.enqueues())
	require.Contains(t, h.logs.joined(), "no secret")
}

func TestTheBodyIsBoundedBeforeItIsRead(t *testing.T) {
	h := newHarness(t, Config{MaxBodyBytes: 64})

	// Well past the cap, and validly signed: the cap is a memory bound, so it has to
	// bite before anything is verified.
	big := pushBody("refs/heads/main/"+strings.Repeat("x", 64), testSHA)
	require.Greater(t, len(big), 64)

	w := h.do(t, webhookRequest(webhookOpts{body: big}))

	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
	require.Empty(t, h.queue.enqueues())
}

func TestOnlyJSONIsParsed(t *testing.T) {
	for _, contentType := range []string{"application/x-www-form-urlencoded", "text/plain", "application/json; boundary"} {
		t.Run(contentType, func(t *testing.T) {
			h := newHarness(t, Config{})
			w := h.do(t, webhookRequest(webhookOpts{contentType: contentType}))
			require.Equal(t, http.StatusUnsupportedMediaType, w.Code)
			require.Zero(t, h.hooks.count())
		})
	}
}

func TestAMissingContentTypeIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	r := webhookRequest(webhookOpts{})
	r.Header.Del("Content-Type")

	require.Equal(t, http.StatusUnsupportedMediaType, h.do(t, r).Code)
	require.Zero(t, h.hooks.count())
}

func TestAJSONContentTypeWithParametersIsAccepted(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.do(t, webhookRequest(webhookOpts{contentType: "application/json; charset=utf-8"}))
	require.Equal(t, http.StatusAccepted, w.Code)
}

func TestAnUnknownHookIsNotFound(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.do(t, webhookRequest(webhookOpts{project: "nobody"}))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, h.queue.enqueues())
}

func TestAnOversizedProjectIdNeverReachesAuth(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.do(t, webhookRequest(webhookOpts{project: strings.Repeat("a", maxHookIDLength+1)}))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Zero(t, h.hooks.count())
}

func TestPLMsRefusalReachesTheGitHostAsAStatusAndNotAsWords(t *testing.T) {
	type testCase struct {
		name string
		err  error
		want int
	}
	for _, tc := range []testCase{
		{"queue full", connect.NewError(connect.CodeResourceExhausted, errors.New("build queue is full (10000)")), http.StatusServiceUnavailable},
		{"no leader", connect.NewError(connect.CodeUnavailable, errors.New("not the leader of build/queue")), http.StatusServiceUnavailable},
		{"slow", connect.NewError(connect.CodeDeadlineExceeded, errors.New("took too long")), http.StatusGatewayTimeout},
		{"unregistered", connect.NewError(connect.CodeFailedPrecondition, errors.New("repository is not registered")), http.StatusAccepted},
		{"bad ref", connect.NewError(connect.CodeInvalidArgument, errors.New("ref is not a branch ref")), http.StatusAccepted},
		{"forge not a peer", connect.NewError(connect.CodeUnauthenticated, errors.New("not over a libp2p stream")), http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.queue.enqueue = func(string, string, string) (string, error) { return "", tc.err }

			w := h.do(t, webhookRequest(webhookOpts{}))

			require.Equal(t, tc.want, w.Code)
			// plm's own words stay in the log and never in the answer.
			require.NotContains(t, bodyOf(t, w), tc.err.Error())
			require.NotContains(t, w.Header().Get("X-Build-Ignored"), tc.err.Error())
			require.Contains(t, h.logs.joined(), tc.err.Error())
		})
	}
}

func TestTheGlobalLimitIsWhatAFloodOfInventedProjectIdsMeets(t *testing.T) {
	h := newHarness(t, Config{
		WebhookRate: Rate{Burst: 2, Per: time.Minute},
		HookRate:    Rate{Burst: 100, Per: time.Minute},
	})

	// Every request names a DIFFERENT project, so the per-hook limiter hands each
	// one a fresh bucket and never fires. Only the global one can stop this.
	codes := []int{}
	for i := range 4 {
		w := h.do(t, webhookRequest(webhookOpts{project: fmt.Sprintf("invented-%d", i)}))
		codes = append(codes, w.Code)
	}

	require.Equal(t, []int{http.StatusNotFound, http.StatusNotFound, http.StatusTooManyRequests, http.StatusTooManyRequests}, codes)
	// Two round trips to auth, not four.
	require.Equal(t, 2, h.hooks.count())
}

func TestOneHooksBurstDoesNotSpendTheWholeNode(t *testing.T) {
	h := newHarness(t, Config{
		HookRate:    Rate{Burst: 2, Per: time.Minute},
		WebhookRate: Rate{Burst: 100, Per: time.Minute},
	})

	for range 2 {
		require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	}
	limited := h.do(t, webhookRequest(webhookOpts{}))
	require.Equal(t, http.StatusTooManyRequests, limited.Code)
	require.Equal(t, "60", limited.Header().Get("Retry-After"))

	// Another project is unaffected: the limit is per hook, not per node.
	require.Equal(t, http.StatusNotFound, h.do(t, webhookRequest(webhookOpts{project: "proj-2"})).Code)

	// And the bucket refills on the clock, not on a sleep.
	h.clock.advance(time.Minute)
	require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
}

func TestARedeliveredWebhookCostsOneLookupNotTwo(t *testing.T) {
	h := newHarness(t, Config{})

	for range 3 {
		require.Equal(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})).Code)
	}

	require.Equal(t, 1, h.hooks.count())
	// Three enqueues, and plm deduplicates them: idempotency lives there, on the
	// job id, and is not imitated here.
	require.Len(t, h.queue.enqueues(), 3)
}

func TestEveryCallOutOfThisProcessCarriesADeadline(t *testing.T) {
	h := newHarness(t, Config{CallTimeout: 25 * time.Millisecond})

	h.do(t, webhookRequest(webhookOpts{}))

	deadline, ok := h.queue.lastContext().Deadline()
	require.True(t, ok, "plm was called with no deadline")
	require.LessOrEqual(t, time.Until(deadline), 25*time.Millisecond)
}

// The properties net/http's ServeMux gives and pkg/http does not.

func TestAWildcardIsOneSegment(t *testing.T) {
	h := newHarness(t, Config{})
	for _, path := range []string{"/hook/a/b", "/hook/"} {
		t.Run(path, func(t *testing.T) {
			r := webhookRequest(webhookOpts{})
			r.URL.Path = path
			require.Equal(t, http.StatusNotFound, h.do(t, r).Code)
		})
	}
}

func TestTheMethodIsPartOfTheRoute(t *testing.T) {
	h := newHarness(t, Config{})
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		r := webhookRequest(webhookOpts{})
		r.Method = method
		require.Equal(t, http.StatusMethodNotAllowed, h.do(t, r).Code, method)
	}
}

func TestNothingElseIsServed(t *testing.T) {
	h := newHarness(t, Config{})
	for _, path := range []string{"/", "/ping", "/hook", "/jobs/" + testProject, "/github/" + testProject} {
		r := webhookRequest(webhookOpts{})
		r.URL.Path = path
		require.Equal(t, http.StatusNotFound, h.do(t, r).Code, path)
	}
}
