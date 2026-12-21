package ingress

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

// lone is a node alone, as plm's routes are made on it.
func lone(t *testing.T) service.Host {
	t.Helper()
	return servicetest.As(servicetest.New(t, peertest.Net(t)), plmclient.Descriptor.Name)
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
			s, err := New(lone(t), tc.cfg, &fakeJobs{})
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
			s, err := New(lone(t), Config{}, &fakeJobs{}, tc.opt)
			require.Nil(t, s)
			require.ErrorContains(t, err, "option")
		})
	}
}

func TestAnOptionsOwnErrorSurvives(t *testing.T) {
	sentinel := errors.New("no")
	s, err := New(lone(t), Config{}, &fakeJobs{}, func(*options) error { return sentinel })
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

// Every guarded route is served once auth and the vault are on the network.
func TestTheRoutesNeedOnlyTheCloud(t *testing.T) {
	h := newHarness(t, Config{})
	h.vaulted(t)
	for _, r := range guardedRoutes() {
		require.Less(t, h.do(t, authed(r.method, r.path, testToken)).Code, 300, r.name)
	}
}

func TestEveryCallOutOfThisProcessCarriesADeadline(t *testing.T) {
	const timeout = 10 * time.Second
	h := newHarness(t, Config{CallTimeout: timeout})

	start := time.Now()
	h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken))
	end := time.Now()

	ctx := h.jobs.lastContext()
	require.NotNil(t, ctx, "the request never reached the queue")
	deadline, ok := ctx.Deadline()
	require.True(t, ok, "the queue was called with no deadline")
	require.False(t, deadline.Before(start.Add(timeout)), "the deadline is not the call timeout's")
	require.False(t, deadline.After(end.Add(timeout)), "the deadline is not the call timeout's")
}
