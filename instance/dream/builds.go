package dream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/taubyte/tau/core/service"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/plm/clients"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/plm/joblog"
)

// builds.go is how a cloud builds a push: through plm, which records what was built
// where every worker reads it. A cloud running no plm builds nothing.

// awaitEvery is how often a job queued at plm is read again until it has ended.
const awaitEvery = 50 * time.Millisecond

// builds is what a cloud builds a push with, and closes with it.
type builds interface {
	build(ctx context.Context, p Push) ([]Outcome, error)
	io.Closer
}

// Build is p built as this cloud builds it, one outcome for each project the push
// was queued for, returned once the push and every job it made have ended, and what
// a deploy among them published is what every node's manifests serves: plm hands a
// run to any builder, and the next push's run may read manifests on a node the
// publication has not reached yet.
func (u *Cloud) Build(ctx context.Context, p Push) ([]Outcome, error) {
	b, err := u.builder()
	if err != nil {
		return nil, err
	}
	outs, err := b.build(ctx, p)
	if err != nil {
		return outs, err
	}
	for _, out := range outs {
		if err := u.deployed(ctx, p, out); err != nil {
			return outs, err
		}
	}
	return outs, nil
}

// deployed waits until every node running manifests serves one pointer for each
// environment a push of a project's configuration repository built.
func (u *Cloud) deployed(ctx context.Context, p Push, out Outcome) error {
	var built []string
	for _, job := range out.Environments {
		if job.GetStatus() == plmv1.JobStatus_JobStatusSuccess {
			built = append(built, job.GetEnvironment())
		}
	}
	if len(built) == 0 {
		return nil
	}
	links, err := u.linksOf(ctx, out.Project, p.Repository)
	if err != nil || !links[0].Main {
		return err
	}
	for _, environment := range built {
		for !u.agree(ctx, out.Project, environment) {
			if err := pause(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// agree is whether every node running manifests serves one pointer for a
// project's environment, and, when the revision publishes one for its region, the
// view its region reads: an object of its own, which can arrive after the pointer.
func (u *Cloud) agree(ctx context.Context, project, environment string) bool {
	var first *manifests.Pointer
	for _, n := range u.nodes() {
		if n.Manifests() == nil || n.Manifests().Local() == nil {
			continue
		}
		at, err := n.Manifests().Local().Resolve(ctx, project, environment)
		switch {
		case err != nil:
			return false
		case first == nil:
			first = &at
		case at.Object != first.Object || at.Revision != first.Revision:
			return false
		}
		manifest, _, err := n.Manifests().Local().Manifest(ctx, project, environment)
		if err != nil || manifest.Revision != at.Revision {
			return false
		}
		region := n.HostOf("").Region()
		if region == "" {
			region = schema.DefaultRegion
		}
		if _, listed := manifest.Views[region]; !listed && !manifest.Whole {
			continue
		}
		viewed, err := n.Manifests().Local().ResolveView(ctx, project, environment, region)
		if err != nil || viewed.Revision != manifest.Revision {
			return false
		}
	}
	return true
}

// builder is the cloud's way of building, settled the first time it is asked for
// and kept until the cloud closes.
func (u *Cloud) builder() (builds, error) {
	u.buildsMu.Lock()
	defer u.buildsMu.Unlock()
	if u.builds != nil {
		return u.builds, nil
	}
	nodes := u.nodes()
	if len(nodes) == 0 {
		return nil, errors.New("dream: a cloud with no node builds nothing")
	}
	var plms []libp2ppeer.ID
	for _, n := range nodes {
		if slices.Contains(n.Services(), service.PLM) {
			plms = append(plms, n.Host().ID())
		}
	}
	if len(plms) == 0 {
		return nil, fmt.Errorf("dream: no node runs %s, so nothing builds a push", service.PLM)
	}
	b, err := u.queued(plms)
	if err != nil {
		return nil, err
	}
	u.builds = b
	return b, nil
}

// guest is the cloud's own peer, which calls its services the way a tool beside
// them would.
func (u *Cloud) guest() (peer.Node, error) {
	if u.visitor == nil {
		g, err := u.mesh.Guest()
		if err != nil {
			return nil, err
		}
		u.visitor = g
	}
	return u.visitor, nil
}

// queued is pushes enqueued at build, over its protocol, and awaited there.
type queued struct {
	jobs *clients.BuildClient
	pool *clients.Pool
}

func (u *Cloud) queued(plms []libp2ppeer.ID) (builds, error) {
	g, err := u.guest()
	if err != nil {
		return nil, err
	}
	pool, err := clients.NewPool(g.Host(), discovery.Static(plms...), descriptor.Protocol, len(plms))
	if err != nil {
		return nil, err
	}
	jobs, err := clients.Builds(pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &queued{jobs: jobs, pool: pool}, nil
}

func (q *queued) build(ctx context.Context, p Push) ([]Outcome, error) {
	jobs, err := q.enqueue(ctx, p)
	if err != nil {
		return nil, err
	}
	outs := make([]Outcome, 0, len(jobs))
	for _, job := range jobs {
		plan, err := q.await(ctx, job.GetId())
		if err != nil {
			return outs, err
		}
		out := Outcome{Project: job.GetProjectId(), Plan: plan}
		for _, child := range plan.GetChildren() {
			environment, err := q.await(ctx, child)
			if err != nil {
				return append(outs, out), err
			}
			out.Environments = append(out.Environments, environment)
		}
		outs = append(outs, out)
	}
	return outs, nil
}

// enqueue is p queued at build, asked again while plm's nodes say Unavailable:
// what they say while none leads the queue, as when a cloud has just started.
func (q *queued) enqueue(ctx context.Context, p Push) ([]*plmv1.QueuedJob, error) {
	for {
		jobs, err := q.jobs.Enqueue(ctx, &plmv1.PushEvent{RepositoryKey: p.Repository, Ref: p.Ref, CommitSha: p.Commit})
		if connect.CodeOf(err) != connect.CodeUnavailable {
			return jobs, err
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

// await is a job once it has ended, read from build until it has.
func (q *queued) await(ctx context.Context, id string) (*plmv1.Job, error) {
	for {
		job, err := q.jobs.Get(ctx, id)
		switch {
		case connect.CodeOf(err) == connect.CodeUnavailable:
		case err != nil:
			return nil, err
		case joblog.Terminal(job.GetStatus()):
			return job, nil
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

// pause is awaitEvery, or ctx's end.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(awaitEvery):
		return nil
	}
}

func (q *queued) Close() error {
	q.pool.Close()
	return nil
}
