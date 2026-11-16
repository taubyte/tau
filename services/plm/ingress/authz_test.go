package ingress

import (
	"errors"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/auth/orgs"
)

type route struct {
	name   string
	method string
	path   string
	want   orgs.Role
}

func guardedRoutes() []route {
	return []route{
		{"list", http.MethodGet, "/jobs/" + testProject, orgs.Viewer},
		{"get", http.MethodGet, "/job/" + testJobID, orgs.Viewer},
		{"cancel", http.MethodPost, "/cancel/" + testJobID, orgs.Contributor},
		{"retry", http.MethodPost, "/retry/" + testJobID, orgs.Contributor},
		{"secrets", http.MethodGet, "/secrets/" + testProject + "/main", orgs.Contributor},
	}
}

var everyRole = []orgs.Role{orgs.None, orgs.Viewer, orgs.Contributor, orgs.Admin, orgs.Owner}

func TestEveryRouteServesItsRoleAndAboveAndDeniesBelow(t *testing.T) {
	for _, r := range guardedRoutes() {
		for _, role := range everyRole {
			t.Run(r.name+"/"+role.String(), func(t *testing.T) {
				h := newHarness(t, Config{}, WithLinker(linkedTestProject(t)), WithVault(&fakeVault{}))
				h.projects.role = func(string, string) (orgs.Role, error) { return role, nil }
				w := h.do(t, authed(r.method, r.path, testToken))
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
			h := newHarness(t, Config{}, WithLinker(linkedTestProject(t)), WithVault(&fakeVault{}))
			reached := false
			h.jobs.get = func(string) (*plmv1.Job, error) { reached = true; return nil, nil }
			h.projects.role = func(string, string) (orgs.Role, error) { reached = true; return orgs.Owner, nil }

			require.Equal(t, http.StatusUnauthorized, h.do(t, authed(r.method, r.path, "")).Code)
			require.Equal(t, http.StatusUnauthorized, h.do(t, authed(r.method, r.path, "not-a-tau-token")).Code)
			require.False(t, reached)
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
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t, Config{})
			h.callers.caller = func(string) (string, error) { return c.user, c.err }
			w := h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken))
			require.Equal(t, c.want, w.Code)
			require.NotContains(t, bodyOf(t, w), "dial")
		})
	}
}

func TestTheRoleIsAskedForTheCallerOnTheJobsProject(t *testing.T) {
	h := newHarness(t, Config{})
	var asked []string
	h.projects.role = func(project, user string) (orgs.Role, error) {
		asked = append(asked, project+" "+user)
		return orgs.Viewer, nil
	}
	require.Equal(t, http.StatusOK, h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
	require.Equal(t, []string{testProject + " " + testUser}, asked)
}

func TestAJobWhoseRepositoryNoProjectOwnsIsDenied(t *testing.T) {
	h := newHarness(t, Config{})
	h.jobs.get = func(id string) (*plmv1.Job, error) {
		return &plmv1.Job{Id: id, RepositoryKey: "github.com/acme/orphan"}, nil
	}
	require.Equal(t, http.StatusNotFound, h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
}

func TestARoleThatCannotBeReadIsNeverADenial(t *testing.T) {
	h := newHarness(t, Config{})
	h.projects.role = func(string, string) (orgs.Role, error) {
		return orgs.None, connect.NewError(connect.CodeUnavailable, errors.New("register down"))
	}
	require.Equal(t, http.StatusServiceUnavailable, h.do(t, authed(http.MethodGet, "/jobs/"+testProject, testToken)).Code)
	require.Equal(t, http.StatusServiceUnavailable, h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken)).Code)
}

func TestAnUnknownProjectIsTheSameAnswerAsADeniedOne(t *testing.T) {
	h := newHarness(t, Config{})
	w := h.do(t, authed(http.MethodGet, "/jobs/nobody", testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
}

func TestABackendPermissionDenialDoesNotConfirmExistence(t *testing.T) {
	h := newHarness(t, Config{})
	h.jobs.get = func(string) (*plmv1.Job, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("peer may not read"))
	}

	w := h.do(t, authed(http.MethodGet, "/job/"+testJobID, testToken))
	require.Equal(t, http.StatusNotFound, w.Code)
}
