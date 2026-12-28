package ingress

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/git/repokey"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	auth "github.com/taubyte/tau/services/auth/client"
)

// authz.go decides whether a caller may do a thing, on the project: the tau user
// auth verifies the token as, and the role their org or space gives them on it. A
// denial is a 404, so no route is an id oracle.

const bearerPrefix = "Bearer "

// The role each kind of route needs.
const (
	toSee   = auth.Viewer
	toBuild = auth.Contributor
)

// maxIDLength bounds a caller-chosen path segment before it leaves this
// process. Jobs refuses anything that is not a 43-character job id, but
// it should not have to receive a megabyte to say so.
const maxIDLength = 128

// bearer reads the credential. It is deliberately strict about the scheme: a
// token accepted from a query parameter or a cookie is a token that ends up in
// an access log or is sent by a browser the caller did not mean to authorize.
func bearer(r *http.Request) (string, error) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), bearerPrefix)
	if !ok || strings.TrimSpace(token) == "" {
		return "", errUnauthorized
	}
	return token, nil
}

// pathID reads one bounded path value.
func pathID(r *http.Request, name string) (string, error) {
	return boundedPath(r, name, maxIDLength)
}

func boundedPath(r *http.Request, name string, bound int) (string, error) {
	id := r.PathValue(name)
	if id == "" || len(id) > bound {
		return "", errDenied
	}
	return id, nil
}

// caller is the tau user the token was issued to.
func (s *Service) caller(ctx context.Context, token string) (string, error) {
	user, err := s.callers.Caller(ctx, token)
	switch {
	case errors.Is(err, ErrBadCredential), connect.CodeOf(err) == connect.CodeUnauthenticated:
		return "", errUnauthorized
	case unanswered(err):
		s.log("verifying a caller: %v", err)
		return "", errOutOfReach
	case err != nil:
		s.log("verifying a caller: %v", err)
		return "", errUpstream
	case user == "":
		return "", errUnauthorized
	}
	return user, nil
}

// mayTouchProject authorizes a project-scoped route for a caller holding at
// least want, and hands back who they are.
func (s *Service) mayTouchProject(ctx context.Context, token, projectID string, want auth.Role) (string, error) {
	user, err := s.caller(ctx, token)
	if err != nil {
		return "", err
	}
	role, err := s.projects.Role(ctx, projectID, user)
	if err != nil {
		return "", err
	}
	if role < want {
		return "", errDenied
	}
	return user, nil
}

// mayTouchJob authorizes a job-scoped route on the job's project, never its
// repository's, which may belong to several, and hands back the job it had to read
// to do it.
func (s *Service) mayTouchJob(ctx context.Context, token, jobID string, want auth.Role) (*plmv1.Job, error) {
	user, err := s.caller(ctx, token)
	if err != nil {
		return nil, err
	}
	job, err := s.jobs.Get(ctx, jobID)
	if err != nil {
		return nil, err
	}
	role, err := s.projects.Role(ctx, job.GetProjectId(), user)
	if err != nil {
		return nil, err
	}
	if role < want {
		return nil, errDenied
	}
	return job, nil
}

// parseRepositoryKey accepts only repokey's canonical form: parsing the key as an
// https URL must yield itself. Duplicated from jobs/jobid.go to keep
// services/plm's import surface small.
func parseRepositoryKey(key string) (repokey.Key, bool) {
	if key == "" {
		return repokey.Key{}, false
	}
	parsed, err := repokey.Parse("https://" + key)
	if err != nil || parsed.String() != key {
		return repokey.Key{}, false
	}
	return parsed, true
}
