package ingress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/plm/artifact"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/plm/uploads"
)

func manualBuild(token, project string, body any) *http.Request {
	raw, _ := json.Marshal(body)
	return withBody(authed(http.MethodPost, "/build/"+project, token), raw)
}

// building makes testUser a builder of testProject.
func (h *harness) building() { h.links.Grant(testProject, testUser, orgs.Contributor) }

func TestABuilderQueuesABuildByHand(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()

	w := h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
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

	w := h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, []enqueued{{testProject, testRepoKey, "refs/heads/main", testSHA}}, h.jobs.enqueues())

	// The queue answering no job for the project asking is a fault, not some other
	// project's job.
	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return []*plmv1.QueuedJob{{Id: testJobID, ProjectId: otherProject}}, nil
	}
	w = h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
}

func TestWhatAManualBuildRefuses(t *testing.T) {
	type testCase struct {
		token   string
		project string
		body    any
		role    orgs.Role
		links   func(*authmock.Links)
		status  int
		says    string
	}
	for name, c := range map[string]testCase{
		"a viewer": {
			role: orgs.Viewer,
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
		"a ref this cloud does not build": {
			body: buildRequest{Repository: testRepoKey, Ref: "refs/heads/feature", Commit: testSHA}, status: http.StatusUnprocessableEntity, says: "refs/heads/feature is not a ref this cloud builds",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.building()
			if c.role != orgs.None {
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
			w := h.do(t, manualBuild(token, project, c.body))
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
	w := h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "outside this cloud's tenancy")
}

func TestAManualBuildTheBackendRefuses(t *testing.T) {
	h := newHarness(t, Config{})
	h.building()
	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("github.com/acme/pay does not hold refs/heads/main at 1111"))
	}
	w := h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "does not hold refs/heads/main")

	h.jobs.enqueue = func(*plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("no plm node"))
	}
	w = h.do(t, manualBuild(testToken, testProject, buildRequest{Repository: testRepoKey, Ref: "refs/heads/main", Commit: testSHA}))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// aBundle is a developer's build of one file.
func aBundle(t *testing.T, content string) []byte {
	t.Helper()
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "project.yaml"), []byte(content), 0o644))
	var b bytes.Buffer
	require.NoError(t, artifact.PackBundle(&b, tree, []string{"project.yaml"}, nil))
	return b.Bytes()
}

func upload(token, project, ref string, body []byte) *http.Request {
	return withBody(authed(http.MethodPost, "/upload/"+project+"?ref="+ref, token), body)
}

// holdsNothing is a forge that holds no commit.
type holdsNothing struct{}

func (holdsNothing) Checkout(context.Context, string, string, string, string) (string, func(), error) {
	return "", nil, errors.New("not at the forge")
}

// holds says whether the upload directory, in front of a forge holding nothing,
// checks out commit of repository.
func holds(t *testing.T, held *uploads.Dir, repository, commit string) {
	t.Helper()
	_, done, err := held.Checkout(holdsNothing{}).Checkout(t.Context(), "project", repository, "main", commit)
	require.NoError(t, err)
	done()
}

func TestACloudTakesNoUpload(t *testing.T) {
	h, _ := registered(t)
	w := h.do(t, upload("tok-"+testUser, testProject, "refs/heads/main", aBundle(t, "x")))
	require.Equal(t, http.StatusNotFound, w.Code)

	h, _ = registered(t, WithCloudFqdn("tau.example"))
	w = h.do(t, authed(http.MethodGet, "/cloud", "tok-x"))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "uploads")
}

func TestACloudTakesAnUploadAsACommitOfTheConfiguration(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uploads")
	h, l := registeredWith(t, Config{Uploads: dir}, WithCloudFqdn("tau.example"))
	l.Link(testProject, testRepoKey)
	l.Grant(testProject, testUser, orgs.Owner)

	// A BUILDER reads the same directory.
	held, err := uploads.Open(dir)
	require.NoError(t, err)

	w := h.do(t, upload("tok-"+testUser, testProject, "refs/heads/main", aBundle(t, "the bundle")))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	pushed := h.jobs.enqueues()
	require.Len(t, pushed, 1)
	require.Equal(t, testRepoKey, pushed[0].repositoryKey)
	require.Equal(t, "refs/heads/main", pushed[0].ref)
	holds(t, held, testRepoKey, pushed[0].commitSHA)

	w = h.do(t, authed(http.MethodGet, "/cloud", "tok-x"))
	require.Contains(t, w.Body.String(), `"uploads":true`)

	// Somebody who is not a builder on it uploads nothing.
	w = h.do(t, upload("tok-mallory", testProject, "refs/heads/main", aBundle(t, "x")))
	require.Equal(t, http.StatusNotFound, w.Code)

	// A ref this cloud does not plm is refused before the bundle is read.
	w = h.do(t, upload("tok-"+testUser, testProject, "refs/heads/feature", aBundle(t, "feature")))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "only the first upload was kept")

	// A code repository of the project is uploaded as itself; any other is
	// refused.
	l.Link(testProject, "github.com/acme/lib")
	w = h.do(t, withBody(authed(http.MethodPost, "/upload/"+testProject+"?ref=refs/heads/main&repository=github.com/acme/lib", "tok-"+testUser), aBundle(t, "code")))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	code := h.jobs.enqueues()[1]
	require.Equal(t, "github.com/acme/lib", code.repositoryKey)
	holds(t, held, "github.com/acme/lib", code.commitSHA)
	w = h.do(t, withBody(authed(http.MethodPost, "/upload/"+testProject+"?ref=refs/heads/main&repository=github.com/else/lib", "tok-"+testUser), aBundle(t, "code")))
	require.Equal(t, http.StatusUnprocessableEntity, w.Code)

	// A bundle that cannot be kept is refused with why.
	w = h.do(t, upload("tok-"+testUser, testProject, "refs/heads/main", []byte("x")))
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "not a bundle")
	require.Len(t, h.jobs.enqueues(), 2)
}

func TestAnUploadForAProjectWithNoProvenLinkSaysSo(t *testing.T) {
	h := newHarness(t, Config{Uploads: t.TempDir()})
	h.links.Unlink(testProject, testRepoKey)
	h.building()
	w := h.do(t, upload(testToken, testProject, "refs/heads/main", aBundle(t, "x")))
	require.Equal(t, http.StatusConflict, w.Code, "a caller who may touch the project is told why")
	require.Contains(t, w.Body.String(), "no proven main repository")

	// A LINK FORGE HAS NOT PROVEN is no link to build from, even for its owner.
	h, l := registeredWith(t, Config{Uploads: t.TempDir()})
	l.Pending(testProject, testRepoKey)
	l.Grant(testProject, testUser, orgs.Owner)
	w = h.do(t, upload("tok-"+testUser, testProject, "refs/heads/main", aBundle(t, "x")))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	require.Empty(t, h.jobs.enqueues())

	// Somebody with no role on it still learns nothing.
	w = h.do(t, upload("tok-mallory", testProject, "refs/heads/main", aBundle(t, "x")))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestNewRefusesWhatItCannotServeWith(t *testing.T) {
	h := servicetest.As(servicetest.New(t, peertest.Net(t)), descriptor.PLM.Name)
	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err := New(h, Config{Uploads: filepath.Join(file, "below")}, &fakeJobs{})
	require.ErrorContains(t, err, "uploads")

	_, err = New(h, Config{}, nil)
	require.ErrorContains(t, err, "no queue")
}

func TestAViewerReadsWhatADeploymentRuns(t *testing.T) {
	h := newHarness(t, Config{})
	compiled, err := specs.Encode(&pb.Compiled{Object: &pb.Root{Id: testProject, Name: "shop"}})
	require.NoError(t, err)
	h.publishing(t, map[string]string{testProject + "/prod": string(compiled)})
	h.links.Grant(testProject, testUser, orgs.Viewer)

	w := h.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments/prod", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, compiled, w.Body.Bytes())
	require.Equal(t, "application/x-protobuf", w.Header().Get("Content-Type"))

	w = h.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments/preview", testToken))
	require.Equal(t, http.StatusNotFound, w.Code)

	w = h.do(t, authed(http.MethodGet, "/projects/"+otherProject+"/deployments/prod", testToken))
	require.Equal(t, http.StatusNotFound, w.Code)

	w = h.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments/"+strings.Repeat("e", maxIDLength+1), testToken))
	require.Equal(t, http.StatusNotFound, w.Code)

	w = h.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `["prod"]`, w.Body.String())

	w = h.do(t, authed(http.MethodGet, "/projects/"+otherProject+"/deployments", testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestTheDeploymentsOfAProjectWithNone(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{})
	h.links.Grant(testProject, testUser, orgs.Viewer)
	w := h.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments", testToken))
	require.Equal(t, http.StatusOK, w.Code)
	require.JSONEq(t, `[]`, w.Body.String())

	// NO MANIFESTS ON THE NETWORK is no answer, and never an empty one.
	none := newHarness(t, Config{})
	none.links.Grant(testProject, testUser, orgs.Viewer)
	w = none.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments", testToken))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	w = none.do(t, authed(http.MethodGet, "/projects/"+testProject+"/deployments/prod", testToken))
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}
