package jobs

import (
	"context"
	"slices"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/git/repokey"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/plm/linked"
)

// queueHandler is the connect adapter for QueueService: authorize, lead,
// delegate. The split matters because no test outside p2p/rpc can fabricate a
// caller identity, so the logic lives in plain methods.
type queueHandler struct{ s *server }

func (h *queueHandler) Enqueue(ctx context.Context, req *connect.Request[plmv1.PushEvent]) (*connect.Response[plmv1.Queued], error) {
	if err := h.s.allow(ctx, ActEnqueue, req.Msg.GetRepositoryKey()); err != nil {
		return nil, err
	}
	jobs, err := h.s.enqueue(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&plmv1.Queued{Jobs: jobs}), nil
}

// enqueue durably records a push and returns its jobs, one for each project it is
// queued for: the project it names, or every project holding a proven link to the
// repository, since each builds the repository its own way. Idempotent: a job id is
// a function of (project, repository, ref, commit), so queue dedup and this are one
// mechanism. A redelivered webhook can arrive while the first is in flight, so the
// decision and its write are one section (create). Every argument is
// stranger-authored.
func (s *server) enqueue(ctx context.Context, p *plmv1.PushEvent) ([]*plmv1.QueuedJob, error) {
	key, ok := parseRepositoryKey(p.GetRepositoryKey())
	if !ok {
		return nil, errInvalidArgument("repository key %q is not canonical", p.GetRepositoryKey())
	}
	// A shape check, not a second policy filter.
	if !validRef(p.GetRef()) {
		return nil, errInvalidArgument("ref %q is not a branch ref this service will build", p.GetRef())
	}
	if !validCommitSHA(p.GetCommitSha()) {
		return nil, errInvalidArgument("commit %q is not a full object name", p.GetCommitSha())
	}
	if err := s.refusal(key, p.GetRef()); err != nil {
		return nil, err
	}

	if err := s.lead(); err != nil {
		return nil, err
	}

	// An unregistered repository is refused before anything is queued, and a
	// redelivery asks too: a project linked since the first delivery is owed its job.
	projects, err := s.repos.Linking(ctx, key.String())
	if err != nil {
		return nil, s.projectError(key.String(), err)
	}
	if named := p.GetProjectId(); named != "" {
		i := slices.IndexFunc(projects, func(l linked.Project) bool { return l.ID == named })
		if i < 0 {
			return nil, errFailedPrecondition("repository %q is not linked to project %q", key, named)
		}
		projects = projects[i : i+1]
	}

	jobs := make([]*plmv1.QueuedJob, len(projects))
	var fresh []linked.Project
	for i, project := range projects {
		jobs[i] = &plmv1.QueuedJob{Id: jobID(project.ID, key, p.GetRef(), p.GetCommitSha()), ProjectId: project.ID}
		found, err := s.resume(jobs[i].GetId())
		if err != nil {
			return nil, err
		}
		if !found {
			fresh = append(fresh, project)
		}
	}

	// A push it already has for every project is answered whatever the queue holds.
	if len(fresh) > 0 {
		if err := s.admit(key.String()); err != nil {
			return nil, err
		}
	}
	for _, project := range fresh {
		if err := s.create(jobID(project.ID, key, p.GetRef(), p.GetCommitSha()), key.String(), p.GetRef(), p.GetCommitSha(), project); err != nil {
			return nil, err
		}
	}
	return jobs, nil
}

// refusal is why a genuine push is not built here, or nil: a ref this cloud does
// not build, or a repository outside its tenancy. Every push meets it, whoever
// handed it over.
func (s *server) refusal(key repokey.Key, ref string) error {
	if !slices.Contains(s.cfg.EligibleRefs, ref) {
		return errFailedPrecondition("%s is not a ref this cloud builds", ref)
	}
	if s.tenancy.Configured() {
		if err := s.tenancy.Refuse(key); err != nil {
			return errFailedPrecondition("%v", err)
		}
	}
	return nil
}

// resume answers a push this service already has; the read and the push it decides
// are one section, so a cancel's withdrawal cannot be undone.
func (s *server) resume(id string) (bool, error) {
	var found bool
	err := s.withJob(id, func(j *held) error {
		if !j.found() {
			return nil
		}
		found = true
		return j.requeue()
	})
	return found, err
}

// create writes a new job's created event, project row and open row in one delta,
// then its item. The read is taken here behind the queue's barrier, after the auth
// round trip, so a delivery finding the job already there requeues it.
func (s *server) create(id, repositoryKey, ref, commitSHA string, project linked.Project) error {
	return s.withJob(id, func(j *held) error {
		if j.found() {
			return j.requeue()
		}

		now := s.now()
		rec := jobRecord{
			ID:            id,
			Status:        int32(plmv1.JobStatus_JobStatusOpen),
			RepositoryKey: repositoryKey,
			Ref:           ref,
			CommitSHA:     commitSHA,
			ProjectID:     project.ID,
			Configures:    project.Configures,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix(),
		}

		// One entry, so no reader sees a job in some of the three rows; every key comes
		// from the subject and this record.
		if err := j.writes().created(rec).inProject().open().commit("writing"); err != nil {
			return err
		}

		// A plain push, since the record was just written Open by this body.
		if err := j.push(); err != nil {
			return refused(err, "queue push")
		}
		return nil
	})
}

// createEnvironment enqueues the build of one environment of plan's push, or finds
// the one already there. It is a push of its own, admitted by the plan's.
func (s *server) createEnvironment(plan jobRecord, environment, prelude string) (string, error) {
	key, ok := parseRepositoryKey(plan.RepositoryKey)
	if !ok {
		return "", errInternal("plan %s: repository key %q is not canonical", plan.ID, plan.RepositoryKey)
	}
	if environment == "" {
		return "", errInternal("plan %s: an environment with no name", plan.ID)
	}
	id := environmentJobID(plan.ProjectID, key, plan.Ref, plan.CommitSHA, environment)
	return id, s.withJob(id, func(j *held) error {
		if j.found() {
			return j.requeue()
		}
		now := s.now()
		rec := jobRecord{
			ID:            id,
			Status:        int32(plmv1.JobStatus_JobStatusOpen),
			RepositoryKey: plan.RepositoryKey,
			Ref:           plan.Ref,
			CommitSHA:     plan.CommitSHA,
			ProjectID:     plan.ProjectID,
			Environment:   environment,
			Prelude:       prelude,
			Configures:    plan.Configures,
			CreatedAt:     now.Unix(),
			UpdatedAt:     now.Unix(),
		}
		if err := j.writes().created(rec).inProject().open().commit("writing"); err != nil {
			return err
		}
		if err := j.push(); err != nil {
			return refused(err, "queue push")
		}
		return nil
	})
}

// admit is the bound on stranger-authored input. Both limits are per this
// consistency domain, both are cheap listings of keys this service already
// keeps, and both answer CodeResourceExhausted — which ingress can turn
// into a 503 and a retry rather than into a failed build.
func (s *server) admit(repositoryKey string) error {
	ready, claimed, err := s.work.Depth()
	if err != nil {
		return err
	}
	if ready+claimed >= s.cfg.MaxQueueDepth {
		return errResourceExhausted("build queue is full (%d)", s.cfg.MaxQueueDepth)
	}
	open, err := s.outstanding(repositoryKey)
	if err != nil {
		return err
	}
	if open >= s.cfg.MaxOpenPerRepo {
		return errResourceExhausted("repository %q already has %d jobs outstanding", repositoryKey, open)
	}
	return nil
}

// outstanding is how many of a repository's jobs have an open row: each job once,
// however many reopenings it has had.
func (s *server) outstanding(repositoryKey string) (int, error) {
	ctx, stop := context.WithTimeout(context.Background(), s.cfg.Queue.ApplyTimeout)
	defer stop()
	keys, err := s.records.List(ctx, openRows(repositoryKey))
	if err != nil {
		return 0, errUnavailable("listing %q's outstanding jobs: %v", repositoryKey, err)
	}
	jobs := map[string]bool{}
	for _, key := range keys {
		if _, id, err := parseOpenRow(key); err == nil {
			jobs[id] = true
		}
	}
	return len(jobs), nil
}

// projectError keeps auth's code for an unknown repository and maps anything else
// to Unavailable.
func (s *server) projectError(repositoryKey string, err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return errFailedPrecondition("repository %q is not registered with this cloud", repositoryKey)
	case connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodePermissionDenied:
		return err
	default:
		return errUnavailable("resolving the project for %q: %v", repositoryKey, err)
	}
}

// readRecord is one job, as the fold of its events on this node's replica. Its
// callers: enter() (before handing a body its handle) and job() (decides no
// write).
func (s *server) readRecord(id string) (jobRecord, bool, error) {
	ctx, stop := context.WithTimeout(context.Background(), s.cfg.Queue.ApplyTimeout)
	defer stop()
	return s.journal.read(ctx, id)
}
