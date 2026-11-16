package ingress

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewRefusesEveryMissingDependency(t *testing.T) {
	projects, jobs, callers := &fakeProjects{}, &fakeJobs{}, &fakeCallers{}

	type testCase struct {
		name string
		call func() (*Service, error)
		want string
	}
	for _, tc := range []testCase{
		// Omitted entirely: the option was never passed.
		{"no projects", func() (*Service, error) {
			return New(Config{}, WithJobs(jobs), WithCallers(callers))
		}, "projects"},
		{"no queue", func() (*Service, error) {
			return New(Config{}, WithProjects(projects), WithCallers(callers))
		}, "queue"},
		{"no callers", func() (*Service, error) {
			return New(Config{}, WithProjects(projects), WithJobs(jobs))
		}, "verify a caller"},

		// Passed as nil: the option itself refuses, so a bad argument fails
		// where it was written rather than at the end of New.
		{"a nil projects", func() (*Service, error) { return New(Config{}, WithProjects(nil)) }, "projects"},
		{"a nil queue", func() (*Service, error) { return New(Config{}, WithJobs(nil)) }, "queue"},
		{"nil callers", func() (*Service, error) { return New(Config{}, WithCallers(nil)) }, "verify a caller"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := tc.call()
			require.Nil(t, s)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNewRefusesAnUnusableConfig(t *testing.T) {
	type testCase struct {
		name string
		cfg  Config
		want string
	}
	for _, tc := range []testCase{
		{"negative call timeout", Config{CallTimeout: -time.Second}, "callTimeout"},
		{"negative follow backoff", Config{FollowBackoff: -time.Second}, "followBackoff"},
		{"negative follow backoff ceiling", Config{FollowBackoffMax: -time.Second}, "followBackoffMax"},
		{"negative cache size", Config{CallerCacheMax: -1}, "callerCacheMax"},
		{"negative caller burst", Config{CallerRate: Rate{Burst: -1, Per: time.Second}}, "callerRate"},
		{"negative job period", Config{JobRate: Rate{Burst: 1, Per: -time.Second}}, "jobRate"},
		{"a caller rate with no period", Config{CallerRate: Rate{Burst: 5}}, "no period"},
		{"a job rate with no period", Config{JobRate: Rate{Burst: 5}}, "no period"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(tc.cfg, WithProjects(&fakeProjects{}), WithJobs(&fakeJobs{}), WithCallers(&fakeCallers{}))
			require.Nil(t, s)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestNewRefusesANilOption(t *testing.T) {
	type testCase struct {
		name string
		opt  Option
	}
	for _, tc := range []testCase{
		{"clock", WithClock(nil)},
		{"logger", WithLogger(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := New(Config{}, WithProjects(&fakeProjects{}), WithJobs(&fakeJobs{}), WithCallers(&fakeCallers{}), tc.opt)
			require.Nil(t, s)
			require.ErrorContains(t, err, "option")
		})
	}
}

func TestAnOptionsOwnErrorSurvives(t *testing.T) {
	sentinel := errors.New("no")
	s, err := New(Config{}, WithProjects(&fakeProjects{}), WithJobs(&fakeJobs{}), WithCallers(&fakeCallers{}),
		func(*options) error { return sentinel })
	require.Nil(t, s)
	require.ErrorIs(t, err, sentinel)
}

// plm binds nothing: its routes are a handler its node's HTTP serves (D111).
func TestTheRoutesAreAHandlerTheNodeServes(t *testing.T) {
	h := newHarness(t, Config{})

	srv := httptest.NewServer(h.Handler())
	t.Cleanup(srv.Close)
	resp, err := http.Get(fmt.Sprintf("%s/job/%s", srv.URL, testJobID))
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestServiceNeedsOnlyFakes(t *testing.T) {
	s, err := New(Config{}, WithProjects(&fakeProjects{}), WithJobs(&fakeJobs{}), WithCallers(&fakeCallers{}),
		WithLinker(linkedTestProject(t)), WithVault(&fakeVault{}))
	require.NoError(t, err)

	for _, r := range guardedRoutes() {
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, authed(r.method, r.path, testToken))
		require.Less(t, w.Code, 300, r.name)
	}
}

func TestEveryCallOutOfThisProcessCarriesADeadline(t *testing.T) {
	h := newHarness(t, Config{CallTimeout: 25 * time.Millisecond})

	h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken))

	deadline, ok := h.jobs.lastContext().Deadline()
	require.True(t, ok, "the queue was called with no deadline")
	require.LessOrEqual(t, time.Until(deadline), 25*time.Millisecond)
}
