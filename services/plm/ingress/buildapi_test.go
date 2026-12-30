package ingress

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	auth "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

func manualBuild(token, project string, body any) *http.Request {
	raw, _ := json.Marshal(body)
	return withBody(authed(http.MethodPost, "/build/"+project, token), raw)
}

// building makes testUser a builder of testProject.
func (h *harness) building() { h.links.Grant(testProject, testUser, auth.Contributor) }

func TestABuilderQueuesABuildByHand(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()

	w := h.answer(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())

	var got queued
	require.NoError(t, json.NewDecoder(strings.NewReader(bodyOf(t, w))).Decode(&got))
	require.Equal(t, testJobID, got.JobID)
	require.Equal(t, []enqueued{{testProject, testRepoKey, "refs/heads/main", testSHA}}, h.jobs.enqueues())
}

// A REPOSITORY OTHER PROJECTS SHARE is built by hand for the project asking alone:
// a builder on one project queues no build of another's.
func TestABuildByHandOfASharedRepositoryIsQueuedForItsProjectAlone(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()
	h.links.Link(otherProject, testRepoKey)

	w := h.answer(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, []enqueued{{testProject, testRepoKey, "refs/heads/main", testSHA}}, h.jobs.enqueues())

	// The queue answering no job for the project asking is a fault, not some other
	// project's job.
	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return []*plmv1.QueuedJob{{Id: testJobID, ProjectId: otherProject}}, nil
	}
	w = h.answer(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
}

func TestWhatAManualBuildRefuses(t *testing.T) {
	type testCase struct {
		token   string
		project string
		body    any
		role    auth.Role
		links   func(*authmock.Links)
		status  int
		says    string
	}
	for name, c := range map[string]testCase{
		"a viewer": {
			role: auth.Viewer,
			body: buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusNotFound,
		},
		"no credential": {
			token: "-", body: buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusUnauthorized,
		},
		"a body that is not one": {
			body: "nonsense", status: http.StatusBadRequest, says: "repository_key",
		},
		"a key that is not canonical": {
			body: buildRequest{Repository: "GitHub.com/Acme/Pay", Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusBadRequest, says: "not a repository key",
		},
		"another project's repository": {
			links: func(l *authmock.Links) { l.Unlink(testProject, testRepoKey); l.Link(otherProject, testRepoKey) },
			body:  buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusUnprocessableEntity, says: "not linked to this project",
		},
		"a repository nobody linked": {
			links: func(l *authmock.Links) { l.Unlink(testProject, testRepoKey) },
			body:  buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusUnprocessableEntity, says: "not linked to this project",
		},
		"a register that cannot answer": {
			links: func(l *authmock.Links) {
				l.FailOn(authmock.AskLinks, connect.NewError(connect.CodeUnavailable, errors.New("down")))
			},
			body: buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}, status: http.StatusServiceUnavailable,
		},
		"a short commit": {
			body: buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: "1111"}, status: http.StatusBadRequest, says: "40-character",
		},
		"a ref that is neither a branch nor a tag": {
			body: buildRequest{Repository: testRepoKey, Ref: "refs/pull/1/head", Commit: testSHA}, status: http.StatusUnprocessableEntity, says: "refs/pull/1/head is neither a branch nor a tag",
		},
		"a tag with no name": {
			body: buildRequest{Repository: testRepoKey, Ref: "refs/tags/", Commit: testSHA}, status: http.StatusUnprocessableEntity, says: "neither a branch nor a tag",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.building()
			if c.role != auth.None {
				h.links.Grant(testProject, testUser, c.role)
			}
			if c.links != nil {
				c.links(h.links)
			}
			token := testToken
			if c.token == "-" {
				token = ""
			}
			project := testProject
			if c.project != "" {
				project = c.project
			}
			send := h.answer
			if c.status == http.StatusServiceUnavailable {
				send = h.do
			}
			w := send(t, manualBuild(token, project, c.body))
			require.Equal(t, c.status, w.Code, w.Body.String())
			require.Contains(t, w.Body.String(), c.says)
			require.Empty(t, h.jobs.enqueues())
		})
	}
}

// THE TENANCY IS THE QUEUE'S to hold, for every push; a manual build outside it
// is told the queue's reason.
func TestAManualBuildOutsideTheTenancy(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()
	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New(testRepoKey+" is outside this cloud's tenancy; it serves github.com/someone-else"))
	}
	w := h.answer(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "outside this cloud's tenancy")
}

func TestAManualBuildTheBackendRefuses(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()
	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("github.com/acme/pay does not hold refs/heads/main at 1111"))
	}
	w := h.answer(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "does not hold refs/heads/main")

	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("no plm node"))
	}
	w = h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// A CLOUD RUNS ONLY WHAT IT BUILT: no door takes a developer's build in, and the
// cloud says nothing of one.
func TestACloudTakesNoUpload(t *testing.T) {
	h, l := registered(t, WithCloudFqdn("tau.example"))
	l.Grant(testProject, testUser, auth.Owner)
	w := h.do(t, withBody(authed(http.MethodPost, "/upload/"+testProject+"?ref=refs/heads/main", "tok-"+testUser), []byte("a build")))
	require.Equal(t, http.StatusNotFound, w.Code)
	require.Empty(t, h.jobs.enqueues())

	w = h.answer(t, authed(http.MethodGet, "/cloud", "tok-x"))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "uploads")
}

func TestNewRefusesWhatItCannotServeWith(t *testing.T) {
	h := servicetest.As(servicetest.New(t, peertest.Net(t)), plmclient.Descriptor.Name)
	_, err := New(h, Config{}, nil)
	require.ErrorContains(t, err, "no queue")
}

// Another plm node's jobs are what the routes ask when this one does not lead.
var _ Jobs = (*plmclient.Builds)(nil)
