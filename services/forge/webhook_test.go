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

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/plm/plmtest"
)

func TestAVerifiedPushIsQueuedAndTheCallerIsToldNothing(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		w := h.answer(t, webhookRequest(webhookOpts{}))

		require.Equal(t, http.StatusAccepted, w.Code)
		require.Empty(t, bodyOf(t, w))
		push := plmtest.Push{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}
		h.handed(t, faulted, push)
		// The id is logged, where an operator tracing a delivery can find it.
		require.Contains(t, h.logs.joined(), plmtest.JobOf(plmtest.ProjectOf(testRepoKey), push))
	})
}

// A repository several projects link is one push to plm, and forge logs the job plm
// queued for each.
func TestAPushToASharedRepositoryLogsEveryProjectsJob(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		h.queue.Belongs(testRepoKey, "project-a", "project-b")

		w := h.answer(t, webhookRequest(webhookOpts{}))

		require.Equal(t, http.StatusAccepted, w.Code)
		push := plmtest.Push{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}
		h.handed(t, faulted, push)
		for _, project := range []string{"project-a", "project-b"} {
			require.Contains(t, h.logs.joined(), "job "+plmtest.JobOf(project, push)+" of project "+project)
		}
	})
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

			w := h.answer(t, webhookRequest(webhookOpts{}))

			require.Equal(t, tc.status, w.Code)
			require.Equal(t, tc.says, w.Header().Get("X-Build-Ignored"))
			require.Empty(t, h.pushed())
		})
	}
}

func TestWhatIsQueuedIsWhatWasVerified(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		h.deliveries.verify = func(Hook, http.Header, []byte) (Push, error) {
			return Push{Repository: "gitlab.example.com/group/sub/pay", Ref: "refs/heads/main", Commit: testSHA}, nil
		}

		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		h.handed(t, faulted, plmtest.Push{Repository: "gitlab.example.com/group/sub/pay", Ref: "refs/heads/main", Commit: testSHA})
	})
}

// WHICH PUSHES BUILD IS PLM'S: every verified push reaches it, a feature branch's and
// a tag's as main's, for its plan to read what each feeds.
func TestEveryVerifiedPushIsHandedToPLMWhateverItsRef(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		for _, ref := range []string{"refs/heads/feature/x", "refs/tags/v1.2.3"} {
			w := h.answer(t, webhookRequest(webhookOpts{body: pushBody(ref, testSHA)}))
			require.Equal(t, http.StatusAccepted, w.Code, ref)
			require.Empty(t, w.Header().Get("X-Build-Ignored"), ref)
		}
		h.handed(t, faulted,
			plmtest.Push{Repository: testRepoKey, Ref: "refs/heads/feature/x", Commit: testSHA},
			plmtest.Push{Repository: testRepoKey, Ref: "refs/tags/v1.2.3", Commit: testSHA})
	})
}

func TestAQueryParameterCannotChooseTheHook(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		h.links.Unlink(testProject, testRepoKey)

		r := webhookRequest(webhookOpts{})
		r.URL.RawQuery = "projectId=forged"
		w := h.answer(t, r)

		require.Equal(t, http.StatusNotFound, w.Code)
		asks := h.links.Asks()
		if !faulted() {
			require.Equal(t, []authmock.Ask{{Project: testProject}}, asks)
		}
		// A delivery the network lost is delivered again, and asks again: only ever
		// for the hook its path names.
		require.NotEmpty(t, asks)
		for _, a := range asks {
			require.Equal(t, authmock.Ask{Project: testProject}, a)
		}
	})
}

func TestAnEmptySecretIsAFailureAndNeverASkippedMAC(t *testing.T) {
	h := newHarness(t, Config{})
	h.hooked(Hook{Repositories: []HookRepository{{Key: testRepoKey}}})

	w := h.do(t, webhookRequest(webhookOpts{omitSig: true}))

	require.Equal(t, http.StatusInternalServerError, w.Code)
	require.Empty(t, h.pushed())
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
	require.Empty(t, h.pushed())
}

func TestOnlyJSONIsParsed(t *testing.T) {
	for _, contentType := range []string{"application/x-www-form-urlencoded", "text/plain", "application/json; boundary"} {
		t.Run(contentType, func(t *testing.T) {
			h := newHarness(t, Config{})
			w := h.do(t, webhookRequest(webhookOpts{contentType: contentType}))
			require.Equal(t, http.StatusUnsupportedMediaType, w.Code)
			require.Zero(t, h.lookups())
		})
	}
}

func TestAMissingContentTypeIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	r := webhookRequest(webhookOpts{})
	r.Header.Del("Content-Type")

	require.Equal(t, http.StatusUnsupportedMediaType, h.do(t, r).Code)
	require.Zero(t, h.lookups())
}

func TestAJSONContentTypeWithParametersIsAccepted(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.answer(t, webhookRequest(webhookOpts{contentType: "application/json; charset=utf-8"}))
	require.Equal(t, http.StatusAccepted, w.Code)
}

func TestAnUnknownHookIsNotFound(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.answer(t, webhookRequest(webhookOpts{project: "nobody"}))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, h.pushed())
}

func TestAnOversizedProjectIdNeverReachesAuth(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.do(t, webhookRequest(webhookOpts{project: strings.Repeat("a", maxHookIDLength+1)}))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Zero(t, h.lookups())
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
			untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
				h.queue.Fail(tc.err)

				send := h.answer
				if tc.want == http.StatusServiceUnavailable {
					send = h.do
				}
				w := send(t, webhookRequest(webhookOpts{}))

				require.Equal(t, tc.want, w.Code)
				// plm's own words stay in the log and never in the answer.
				require.NotContains(t, bodyOf(t, w), tc.err.Error())
				require.NotContains(t, w.Header().Get("X-Build-Ignored"), tc.err.Error())
				if !faulted() {
					require.Contains(t, h.logs.joined(), tc.err.Error())
				}
			})
		})
	}
}

func TestTheGlobalLimitIsWhatAFloodOfInventedProjectIdsMeets(t *testing.T) {
	cfg := Config{
		WebhookRate: Rate{Burst: 2, Per: time.Minute},
		HookRate:    Rate{Burst: 100, Per: time.Minute},
	}
	untilIntact(t, with(cfg), func(t *testing.T, h *harness, faulted func() bool) {
		// Every request names a DIFFERENT project, so the per-hook limiter hands each
		// one a fresh bucket and never fires. Only the global one can stop this.
		var codes []int
		for i := range 4 {
			w := h.do(t, webhookRequest(webhookOpts{project: fmt.Sprintf("invented-%d", i)}))
			codes = append(codes, w.Code)
			if i < 2 {
				answered(t, http.StatusNotFound, w, faulted)
			}
		}

		require.Equal(t, []int{http.StatusTooManyRequests, http.StatusTooManyRequests}, codes[2:])
		// Two round trips to auth, not four.
		lookups := h.lookups()
		require.LessOrEqual(t, lookups, 2)
		if !faulted() {
			require.Equal(t, 2, lookups)
		}
	})
}

func TestOneHooksBurstDoesNotSpendTheWholeNode(t *testing.T) {
	cfg := Config{
		HookRate:    Rate{Burst: 2, Per: time.Minute},
		WebhookRate: Rate{Burst: 100, Per: time.Minute},
	}
	untilIntact(t, with(cfg), func(t *testing.T, h *harness, faulted func() bool) {
		for range 2 {
			answered(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})), faulted)
		}
		limited := h.do(t, webhookRequest(webhookOpts{}))
		require.Equal(t, http.StatusTooManyRequests, limited.Code)
		require.Equal(t, "60", limited.Header().Get("Retry-After"))

		// Another project is unaffected: the limit is per hook, not per node.
		answered(t, http.StatusNotFound, h.do(t, webhookRequest(webhookOpts{project: "proj-2"})), faulted)

		// And the bucket refills on the clock, not on a sleep.
		h.clock.advance(time.Minute)
		answered(t, http.StatusAccepted, h.do(t, webhookRequest(webhookOpts{})), faulted)
	})
}

func TestARedeliveredWebhookCostsOneLookupNotTwo(t *testing.T) {
	untilIntact(t, with(Config{}), func(t *testing.T, h *harness, faulted func() bool) {
		for range 3 {
			require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		}

		// Three enqueues, and plm deduplicates them: idempotency lives there, on the
		// job id, and is not imitated here.
		pushed := h.pushed()
		if !faulted() {
			require.Equal(t, 1, h.lookups())
			require.Len(t, pushed, 3)
		}
		require.GreaterOrEqual(t, len(pushed), 3)
	})
}

func TestEveryCallOutOfThisProcessCarriesADeadline(t *testing.T) {
	const timeout = 10 * time.Second
	untilIntact(t, with(Config{CallTimeout: timeout}), func(t *testing.T, h *harness, faulted func() bool) {
		start := time.Now()
		require.Equal(t, http.StatusAccepted, h.answer(t, webhookRequest(webhookOpts{})).Code)
		end := time.Now()

		pushes := h.queue.Pushes()
		require.NotEmpty(t, pushes, "the push never reached plm")
		if !faulted() {
			require.Len(t, pushes, 1)
		}
		deadline := h.queue.Deadline()
		require.False(t, deadline.IsZero(), "plm was called with no deadline")
		// The wire carries what is left of the timeout in whole milliseconds.
		require.False(t, deadline.Before(start.Add(timeout-time.Millisecond)), "the deadline is not the call timeout's")
		require.False(t, deadline.After(end.Add(timeout)), "the deadline is not the call timeout's")
	})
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
