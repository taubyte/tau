package ingress

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// keeping is testJobID's record naming its log and its resource's artifact by the
// cids storage kept them under.
func keeping(log, asset string) func(string) (*plmv1.Job, error) {
	return func(id string) (*plmv1.Job, error) {
		if id != testJobID {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("no job "+id))
		}
		return &plmv1.Job{
			Id: id, Status: plmv1.JobStatus_JobStatusSuccess, RepositoryKey: testRepoKey, Ref: "refs/heads/main",
			CommitSha: testSHA, Timestamp: 1700000000, Attempt: 1, ProjectId: testProject,
			Logs: map[string]string{"2026-01-01T00:00:00Z": log}, AssetCid: map[string]string{"resource-1": asset},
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

func TestJobAssets(t *testing.T) {
	h := newHarness(t, Config{})
	cids := h.storing(t, lzwOf(t, "built ok\n"), "\x00wasm")
	h.jobs.get = keeping(cids[0], cids[1])

	w := h.do(t, authed(http.MethodGet, "/job/"+testJobID+"/logs/2026-01-01T00:00:00Z", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "built ok\n", said(t, w.Body), "a stored log is its events, as /logs serves them")
	require.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))

	w = h.do(t, authed(http.MethodGet, "/job/"+testJobID+"/assets/resource-1", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "\x00wasm", bodyOf(t, w))

	for path, want := range map[string]int{
		"/job/" + testJobID + "/assets/" + cids[1]: http.StatusNotFound,
		"/job/" + testJobID + "/logs/other":        http.StatusNotFound,
		"/job/nope/assets/resource-1":              http.StatusNotFound,
	} {
		require.Equal(t, want, h.do(t, authed(http.MethodGet, path, testToken)).Code, path)
	}
	require.Equal(t, http.StatusUnauthorized, h.do(t, authed(http.MethodGet, "/job/"+testJobID+"/assets/resource-1", "stranger")).Code)

	// AN ARTIFACT STORAGE DOES NOT HOLD is the store's failure, and none to read from
	// is out of reach.
	bad := newHarness(t, Config{})
	bad.storing(t)
	require.Equal(t, http.StatusBadGateway, bad.do(t, authed(http.MethodGet, "/job/"+testJobID+"/assets/resource-1", testToken)).Code)

	none := newHarness(t, Config{})
	require.Equal(t, http.StatusServiceUnavailable, none.do(t, authed(http.MethodGet, "/job/"+testJobID+"/assets/resource-1", testToken)).Code)
}

func TestCloud(t *testing.T) {
	h := newHarness(t, Config{}, WithCloudFqdn("tau.example.com"))
	w := h.do(t, authed(http.MethodGet, "/cloud", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `{"fqdn":"tau.example.com"}`, bodyOf(t, w))
	require.Equal(t, http.StatusUnauthorized, h.do(t, authed(http.MethodGet, "/cloud", "")).Code)
	require.Equal(t, http.StatusServiceUnavailable, newHarness(t, Config{}).do(t, authed(http.MethodGet, "/cloud", testToken)).Code)
	limited := newHarness(t, Config{CallerRate: Rate{Burst: 1, Per: 1e12}}, WithCloudFqdn("x"))
	limited.do(t, authed(http.MethodGet, "/cloud", testToken))
	require.Equal(t, http.StatusTooManyRequests, limited.do(t, authed(http.MethodGet, "/cloud", testToken)).Code)
}
