package ingress

import (
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	auth "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

type route struct {
	name   string
	method string
	path   string
	want   auth.Role
}

func guardedRoutes() []route {
	return []route{
		{"list", http.MethodGet, "/jobs/" + testProject, auth.Viewer},
		{"get", http.MethodGet, "/job/" + testJobID, auth.Viewer},
		{"cancel", http.MethodPost, "/cancel/" + testJobID, auth.Contributor},
		{"retry", http.MethodPost, "/retry/" + testJobID, auth.Contributor},
	}
}

var everyRole = []auth.Role{auth.None, auth.Viewer, auth.Contributor, auth.Admin, auth.Owner}

func TestEveryRouteServesItsRoleAndAboveAndDeniesBelow(t *testing.T) {
	for _, r := range guardedRoutes() {
		for _, role := range everyRole {
			t.Run(r.name+"/"+role.String(), func(t *testing.T) {
				h := newHarness(t, Config{})
				h.links.Grant(testProject, testUser, role)
				w := h.answer(t, authed(r.method, r.path, testToken))
				if role >= r.want {
					require.Less(t, w.Code, 300, bodyOf(t, w))
				} else {
					require.Equal(t, http.StatusNotFound, w.Code)
				}
			})
		}
	}
}

func TestACallerWhoProvedNothingLearnsNothing(t *testing.T) {
	for _, r := range guardedRoutes() {
		t.Run(r.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			reached := false
			h.jobs.get = func(string) (*plmv1.Job, error) { reached = true; return nil, nil }

			require.Equal(t, http.StatusUnauthorized, h.do(t, authed(r.method, r.path, "")).Code)
			require.Equal(t, http.StatusUnauthorized, h.answer(t, authed(r.method, r.path, "not-a-tau-token")).Code)
			require.False(t, reached)
			require.Empty(t, h.links.RolesAsked())
		})
	}
}

func TestOnlyABearerSchemeIsRead(t *testing.T) {
	for _, header := range []string{"", "Basic dXNlcjpwYXNz", "Bearer", "Bearer ", "Token x", "bearer x"} {
		t.Run(header, func(t *testing.T) {
			h := newHarness(t, Config{})
			r := authed(http.MethodGet, "/job/"+testJobID, "")
			if header != "" {
				r.Header.Set("Authorization", header)
			}
			require.Equal(t, http.StatusUnauthorized, h.do(t, r).Code)
		})
	}
}

func TestAuthsAnswersAboutACaller(t *testing.T) {
	type testCase struct {
		name string
		err  error
		user string
		want int
	}
	for _, c := range []testCase{
		{"unauthenticated", connect.NewError(connect.CodeUnauthenticated, errors.New("revoked")), "", http.StatusUnauthorized},
		{"no user", nil, "", http.StatusUnauthorized},
		{"auth is down", errors.New("dial"), "", http.StatusBadGateway},
		{"auth's answer was lost", connect.NewError(connect.CodeUnavailable, errors.New("dial")), "", http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			if c.err != nil {
				h.ids.Fail(c.err)
			}
			h.ids.Issue(testToken, c.user)
			send := h.answer
			if c.want == http.StatusServiceUnavailable {
				send = h.do
			}
			w := send(t, authed(http.MethodGet, "/job/"+testJobID, testToken))
			require.Equal(t, c.want, w.Code)
			require.NotContains(t, bodyOf(t, w), "dial")
		})
	}
}

// rolesAsked asserts auth was asked want's roles: exactly, on a run the network
// carried intact; on a faulted one, a call sent again or one whose answer was lost
// asks a role again, so want's and only want's.
func rolesAsked(t *testing.T, h *harness, want []string, faulted func() bool) {
	t.Helper()
	got := h.links.RolesAsked()
	if faulted() {
		require.Subset(t, got, want)
		require.Subset(t, want, got)
		return
	}
	require.Equal(t, want, got)
}

func TestTheRoleIsAskedForTheCallerOnTheJobsProject(t *testing.T) {
	untilIntact(t, func(t *testing.T) *harness { return newHarness(t, Config{}) }, func(t *testing.T, h *harness, faulted func() bool) {
		h.links.Grant(testProject, testUser, auth.Viewer)
		require.Equal(t, http.StatusOK, h.answer(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
		rolesAsked(t, h, []string{testProject + " " + testUser}, faulted)
	})
}

// A JOB IS ITS PROJECT'S, not its repository's: a repository two projects share is a
// job for each, and a viewer of one reads none of the other's.
func TestAJobIsAuthorizedOnItsOwnProjectNotItsRepositorys(t *testing.T) {
	untilIntact(t, func(t *testing.T) *harness { return newHarness(t, Config{}) }, func(t *testing.T, h *harness, faulted func() bool) {
		h.links.Link(otherProject, testRepoKey)
		h.links.Grant(testProject, testUser, auth.Viewer)
		h.jobs.get = func(id string) (*plmv1.Job, error) {
			return &plmv1.Job{Id: id, RepositoryKey: testRepoKey, ProjectId: otherProject}, nil
		}
		require.Equal(t, http.StatusNotFound, h.answer(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
		rolesAsked(t, h, []string{otherProject + " " + testUser}, faulted)

		h.jobs.get = func(id string) (*plmv1.Job, error) {
			return &plmv1.Job{Id: id, RepositoryKey: "github.com/acme/orphan"}, nil
		}
		require.Equal(t, http.StatusNotFound, h.answer(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code, "a job of no project is nobody's")
	})
}

func TestARoleThatCannotBeReadIsNeverADenial(t *testing.T) {
	h := newHarness(t, Config{})
	h.links.FailOn(authmock.AskRole, connect.NewError(connect.CodeUnavailable, errors.New("register down")))
	require.Equal(t, http.StatusServiceUnavailable, h.do(t, authed(http.MethodGet, "/jobs/"+testProject, testToken)).Code)
	require.Equal(t, http.StatusServiceUnavailable, h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
}

func TestAnUnknownProjectIsTheSameAnswerAsADeniedOne(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.answer(t, authed(http.MethodGet, "/jobs/nobody", testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestABackendPermissionDenialDoesNotConfirmExistence(t *testing.T) {
	h := newHarness(t, Config{})
	h.jobs.get = func(string) (*plmv1.Job, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("peer may not read"))
	}

	w := h.answer(t, authed(http.MethodGet, "/job/"+testJobID, testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
}
