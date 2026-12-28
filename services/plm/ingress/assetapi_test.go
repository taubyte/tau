package ingress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// breaking is a store whose read of what it holds fails after its first `after`
// bytes, as one the network cut does.
type breaking struct {
	held  string
	after int
}

func (b breaking) Read(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(io.MultiReader(strings.NewReader(b.held[:b.after]), cut{})), nil
}

// cut is a stream the network reset.
type cut struct{}

func (cut) Read([]byte) (int, error) {
	return 0, connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
}

func TestALogReadTheNetworkCutIsNeverAWholeOne(t *testing.T) {
	var log strings.Builder
	for i := range 200 {
		fmt.Fprintf(&log, "line %d of a long build\n", i)
	}
	held := lzwOf(t, log.String())
	h := newHarness(t, Config{})
	h.jobs.get = keeping("bafylog")
	path := "/job/" + testJobID + "/logs/2026-01-01T00:00:00Z"

	h.assets = breaking{held: held}
	require.Equal(t, http.StatusServiceUnavailable, h.do(t, authed(http.MethodGet, path, testToken)).Code, "nothing read is to be asked again")

	h.assets = breaking{held: held, after: len(held) / 2}
	var (
		w      *httptest.ResponseRecorder
		wasCut bool
	)
	rpc.Retry{}.Do(t.Context(), func() error {
		w = httptest.NewRecorder()
		if wasCut = h.serve(w, authed(http.MethodGet, path, testToken)); !wasCut && w.Code == http.StatusServiceUnavailable {
			return errComeBack
		}
		return nil
	})
	require.True(t, wasCut, "a log read part way is cut, not ended")
	require.Contains(t, w.Body.String(), "line 0 of a long build")
}

// keeping is testJobID's record naming its log by the cid storage kept it under.
func keeping(log string) func(string) (*plmv1.Job, error) {
	return func(id string) (*plmv1.Job, error) {
		if id != testJobID {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("no job "+id))
		}
		return &plmv1.Job{
			Id: id, Status: plmv1.JobStatus_JobStatusSuccess, RepositoryKey: testRepoKey, Ref: "refs/heads/main",
			CommitSha: testSHA, Timestamp: 1700000000, Attempt: 1, ProjectId: testProject,
			Logs: map[string]string{"2026-01-01T00:00:00Z": log}, AssetCid: map[string]string{"resource-1": "bafyasset"},
		}, nil
	}
}

// lzwOf is the log of a run that said text, as plm stores it.
func lzwOf(t *testing.T, text string) string {
	t.Helper()
	stored, err := io.ReadAll(builderclient.Compressed(bytes.NewReader(logSaying(text))))
	require.NoError(t, err)
	return string(stored)
}

func TestAJobsLogIsReadBackAndItsArtifactIsNot(t *testing.T) {
	h := newHarness(t, Config{})
	cids := h.storing(t, lzwOf(t, "built ok\n"))
	h.jobs.get = keeping(cids[0])

	w := h.answer(t, authed(http.MethodGet, "/job/"+testJobID+"/logs/2026-01-01T00:00:00Z", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "built ok\n", said(t, w.Body), "a stored log is its events, as /logs serves them")
	require.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))

	for path, want := range map[string]int{
		"/job/" + testJobID + "/logs/" + cids[0]:   http.StatusNotFound,
		"/job/" + testJobID + "/logs/other":        http.StatusNotFound,
		"/job/nope/logs/2026-01-01T00:00:00Z":      http.StatusNotFound,
		"/job/" + testJobID + "/assets/resource-1": http.StatusNotFound,
	} {
		require.Equal(t, want, h.answer(t, authed(http.MethodGet, path, testToken)).Code, path)
	}
	require.Equal(t, http.StatusUnauthorized, h.answer(t, authed(http.MethodGet, "/job/"+testJobID+"/logs/2026-01-01T00:00:00Z", "stranger")).Code)

	// A LOG STORAGE DOES NOT HOLD is the store's failure, and none to read from is
	// out of reach.
	bad := newHarness(t, Config{})
	bad.storing(t)
	require.Equal(t, http.StatusBadGateway, bad.answer(t, authed(http.MethodGet, "/job/"+testJobID+"/logs/2026-01-01T00:00:00Z", testToken)).Code)

	none := newHarness(t, Config{})
	require.Equal(t, http.StatusServiceUnavailable, none.do(t, authed(http.MethodGet, "/job/"+testJobID+"/logs/2026-01-01T00:00:00Z", testToken)).Code)
}

func TestCloud(t *testing.T) {
	h := newHarness(t, Config{}, WithCloudFqdn("tau.example.com"))
	w := h.answer(t, authed(http.MethodGet, "/cloud", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"fqdn":"tau.example.com"}`, bodyOf(t, w))
	require.Equal(t, http.StatusUnauthorized, h.do(t, authed(http.MethodGet, "/cloud", "")).Code)
	require.Equal(t, http.StatusServiceUnavailable, newHarness(t, Config{}).do(t, authed(http.MethodGet, "/cloud", testToken)).Code)
	limited := newHarness(t, Config{CallerRate: Rate{Burst: 1, Per: 1e12}}, WithCloudFqdn("x"))
	limited.do(t, authed(http.MethodGet, "/cloud", testToken))
	require.Equal(t, http.StatusTooManyRequests, limited.do(t, authed(http.MethodGet, "/cloud", testToken)).Code)
}
