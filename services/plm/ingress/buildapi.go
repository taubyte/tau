package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"connectrpc.com/connect"

	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/linked"
)

// buildapi.go is a build asked for by hand: `tau ci run`, and in a cloud only,
// `tau build` uploading its result. A manual plm is authorized as a builder on
// the project, then goes the way a delivered push does; the builder that plans it
// checks out that commit, and fails there if the repository does not hold it. The
// commit is the caller's to name.

// maxBuildBody bounds the one small body a manual plm reads.
const maxBuildBody = 4 << 10

// MaxUploadBytes bounds a cloud's upload: a project's tree and what its
// builds produced.
const MaxUploadBytes = 512 << 20

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

type buildRequest struct {
	Repository string `json:"repository_key"`
	Ref        string `json:"ref"`
	Commit     string `json:"commit_sha"`
}

type queued struct {
	JobID string `json:"job_id"`
}

// handleManualBuild is POST /build/{projectId}.
func (s *Service) handleManualBuild(w http.ResponseWriter, r *http.Request, token, projectID string) {
	var req buildRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBuildBody)).Decode(&req); err != nil {
		respond(w, problem(http.StatusBadRequest, "body must be {repository_key, ref, commit_sha}"))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.CallTimeout)
	defer cancel()

	if _, err := s.mayTouchProject(ctx, token, projectID, toBuild); err != nil {
		respond(w, err)
		return
	}
	if _, ok := parseRepositoryKey(req.Repository); !ok {
		respond(w, problem(http.StatusBadRequest, "not a repository key: "+req.Repository))
		return
	}

	// THE REPOSITORY IS THE PROJECT'S, or this would be a builder on one
	// project queuing builds of another's. It may be other projects' too, and the
	// push is queued for this one alone.
	owners, err := s.projects.Projects(ctx, req.Repository)
	switch {
	case err != nil && !errors.Is(err, linked.ErrNotFound) && connect.CodeOf(err) != connect.CodeNotFound:
		respond(w, err)
		return
	case err != nil || !slices.Contains(owners, projectID):
		respond(w, problem(http.StatusUnprocessableEntity, req.Repository+" is not linked to this project"))
		return
	}

	s.queue(w, ctx, Push{Project: projectID, Repository: req.Repository, Ref: req.Ref, Commit: req.Commit})
}

// queue is a hand-made push from the point it is authorized: shape, a ref that can
// feed an environment, then Enqueue, which holds the push policy every push meets.
func (s *Service) queue(w http.ResponseWriter, ctx context.Context, push Push) {
	if !commitPattern.MatchString(push.Commit) {
		respond(w, problem(http.StatusBadRequest, "commit_sha must be a full 40-character commit"))
		return
	}

	// A REF NOTHING CAN FEED IS A REFUSAL HERE, not the 202 a webhook gets: a forge
	// must not retry a genuine push this cloud ignores, but a person asked for this
	// build and is owed the reason it will not run.
	if !feeds(push.Ref) {
		respond(w, problem(http.StatusUnprocessableEntity, push.Ref+" is neither a branch nor a tag"))
		return
	}

	jobs, err := s.jobs.Enqueue(ctx, &plmv1.PushEvent{ProjectId: push.Project, RepositoryKey: push.Repository, Ref: push.Ref, CommitSha: push.Commit})
	if err != nil {
		// THE QUEUE'S REASON IS THE CALLER'S, for a refusal of the push
		// itself: a commit the forge does not hold at that ref, or a repository
		// outside the tenancy, is what a person who asked for this build is owed,
		// and a builder on the project may know it.
		if connect.CodeOf(err) == connect.CodeFailedPrecondition {
			var ce *connect.Error
			if errors.As(err, &ce) {
				respond(w, problem(http.StatusConflict, ce.Message()))
				return
			}
		}
		respond(w, err)
		return
	}
	for _, job := range jobs {
		if job.GetProjectId() == push.Project {
			s.log("queued job %s for %s %s by hand", job.GetId(), push.Repository, push.Ref)
			writeJSON(w, http.StatusAccepted, queued{JobID: job.GetId()})
			return
		}
	}
	respond(w, connect.NewError(connect.CodeInternal, errors.New("plm queued no job for "+push.Project)))
}

// handleUpload is POST /upload/{projectId}?ref=…[&repository=…], mounted only
// where an Uploads was given. The repository is the project's configuration
// unless it names one of its code repositories: a code repository's plm is
// uploaded as a commit of that repository, and built against what is published.
func (s *Service) handleUpload(w http.ResponseWriter, r *http.Request, token, projectID string) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.CallTimeout)
	defer cancel()

	if _, err := s.mayTouchProject(ctx, token, projectID, toBuild); err != nil {
		respond(w, err)
		return
	}
	record, err := s.linker.ProjectRecord(ctx, projectID)
	if errors.Is(err, linked.ErrNotFound) {
		respond(w, errNotProven)
		return
	}
	if err != nil {
		respond(w, err)
		return
	}

	repository := record.Config
	if named := r.URL.Query().Get("repository"); named != "" && named != record.Config {
		if !slices.Contains(record.Code, named) {
			respond(w, problem(http.StatusUnprocessableEntity, named+" is not linked to this project"))
			return
		}
		repository = named
	}

	// Before the bundle is kept, which a ref nothing builds would leave behind.
	ref := r.URL.Query().Get("ref")
	if !feeds(ref) {
		respond(w, problem(http.StatusUnprocessableEntity, ref+" is neither a branch nor a tag"))
		return
	}

	// THE BODY IS READ UNDER THE REQUEST'S OWN CONTEXT and not CallTimeout,
	// which bounds one call out of this process: a bundle is as slow as the
	// developer's link.
	commit, err := s.uploads.Put(repository, ref, http.MaxBytesReader(w, r.Body, MaxUploadBytes))
	if err != nil {
		s.log("upload for %s: %v", projectID, err)
		respond(w, problem(http.StatusBadRequest, "the bundle could not be read: "+err.Error()))
		return
	}

	s.queue(w, ctx, Push{Project: projectID, Repository: repository, Ref: ref, Commit: commit})
}

// feeds is whether ref is one an environment can be fed by, a branch or a tag: a
// person asking for a build is owed the refusal before anything is kept. Which
// environments it feeds is the plan's to read.
func feeds(ref string) bool {
	for _, kind := range []string{"refs/heads/", "refs/tags/"} {
		if name, ok := strings.CutPrefix(ref, kind); ok && name != "" {
			return true
		}
	}
	return false
}
