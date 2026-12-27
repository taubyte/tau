package registry

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/alecthomas/units"
	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/registry/client"
)

// What an environment keeps. Its project says, for the environment, how many builds
// of each resource it keeps and how much they may take, and the region says
// whatever the project does not. A keep is recorded under the limits its build's own
// revision declares, which the build sends with it, in the commit that records it:
// a push that changes them changes them for its own build, its first included. The
// leader's periodic pass applies the limits of the revision each environment runs
// once a publish has moved what runs.
//
// A build newer than the one the environment's deployment runs is one the
// deployment has not reached yet, and is never dropped; the count is of the builds
// from the one it runs back. Among those, past the count, a build is dropped unless
// a revision manifests keeps runs it: a rollback is a publish of one of those. A
// resource the deployment runs no build of keeps all of its own. Then what is left
// is counted, and a keep that takes it past the size is refused, naming what holds
// the room; a refusal drops nothing. A dropped build's bytes are let go once no
// artifact names them.

// deployments is where the registry reads what a deployment runs: manifests,
// through its client.
type deployments interface {
	manifests.Source
	Revisions(ctx context.Context, project, environment string) ([]manifests.Revision, error)
	Close() error
}

// projects is the compiled projects deployments run, each read once.
type projects = manifests.Cache[*specs.Project]

// errUnloadable is a compiled object that is not a project.
var errUnloadable = errors.New("registry: not a compiled project")

// loadProject is a compiled object as the registry reads it.
func loadProject(compiled []byte) (*specs.Project, error) {
	p, err := specs.Load(compiled)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnloadable, err)
	}
	return p, nil
}

// build is one build of a resource.
type build struct{ resource, commit string }

// limits is what one environment may keep.
type limits struct {
	// versions is how many builds of each resource are kept, and size the most they
	// may take; zero is no limit.
	versions int
	size     int64

	// copies is how many registry nodes hold each artifact's bytes, and regions how
	// many regions the environment runs in: what its bytes count times.
	copies, regions int64

	// runs is the commit each resource of the deployment's current revision runs,
	// by resource id, and deployed every build a revision manifests keeps runs.
	runs     map[string]string
	deployed map[build]bool

	// project is what the environment runs, nil before anything is published: where
	// a refusal reads the names of the resources it names.
	project *specs.Project
}

// limitsOf is what the environment id names keeps by the revision it runs now:
// what that revision declares, and the region's where it says nothing. An
// environment that runs nothing yet keeps what the region says.
func (s *server) limitsOf(ctx context.Context, id client.Identity) (limits, error) {
	l, current, err := s.running(ctx, id)
	if err != nil || current == nil {
		return l, err
	}
	said := l.project.Artifacts()
	destinations := 0
	if !current.Whole {
		destinations = len(current.Views)
	}
	return l.declared(client.Limits{Versions: said.Versions, Size: said.Size, Destinations: destinations}), nil
}

// keeping is what a keep of id is held to: what its build's own revision declares,
// said, and the region's where it says nothing, whatever the environment runs now.
func (s *server) keeping(ctx context.Context, id client.Identity, said client.Limits) (limits, error) {
	l, _, err := s.running(ctx, id)
	if err != nil {
		return limits{}, err
	}
	return l.declared(said), nil
}

// running is what the region's settings keep of the environment id names, with what
// manifests says it runs: the builds its kept revisions run, the project it runs now,
// and current, the revision it runs, nil before anything is published.
func (s *server) running(ctx context.Context, id client.Identity) (limits, *manifests.Manifest, error) {
	region, err := s.region.Settings(ctx)
	if err != nil {
		return limits{}, nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: the region's settings: %w", err))
	}
	l := limits{
		versions: region.ArtifactVersions,
		size:     region.ArtifactSize,
		copies:   int64(max(1, region.RegistryReplicas)),
		regions:  1,
	}
	runs := fmt.Sprintf("what %s/%s runs", id.Project, id.Environment)
	revisions, err := s.deployments.Revisions(ctx, id.Project, id.Environment)
	switch {
	case errors.Is(err, manifests.ErrNotPublished):
		return l, nil, nil
	case err != nil:
		return limits{}, nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: %s: %w", runs, err))
	}
	current := revisions[0].Manifest
	l.runs, l.deployed = current.Builds, map[build]bool{}
	for _, r := range revisions {
		for resource, commit := range r.Manifest.Builds {
			l.deployed[build{resource, commit}] = true
		}
	}
	p, _, err := s.projects.At(ctx, manifests.Deployment{Project: id.Project, Environment: id.Environment})
	switch {
	case errors.Is(err, errUnloadable):
		return limits{}, nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("registry: %s: %w", runs, err))
	case err != nil:
		return limits{}, nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: %s: %w", runs, err))
	}
	l.project = p
	return l, &current, nil
}

// declared is l held to what a revision declares: its count and its size where it
// says them, and the destinations it runs in.
func (l limits) declared(said client.Limits) limits {
	if said.Versions != nil {
		l.versions = int(*said.Versions)
	}
	if said.Size != nil {
		l.size = *said.Size
	}
	l.regions = int64(max(1, said.Destinations))
	return l
}

// querier reads the index: a transaction, or this node's reads.
type querier interface {
	Query(ctx context.Context, query string, args ...any) (*boost.Rows, error)
}

// doomed is every build of the environment l no longer keeps: of each resource,
// those past the count from the one its deployment runs back, that no revision
// kept runs. keeping is never among them.
func (l limits) doomed(ctx context.Context, q querier, project, environment string, keeping client.Identity) ([]client.Identity, error) {
	if l.versions <= 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`SELECT resource, commit_id FROM artifacts WHERE project = ? AND environment = ? ORDER BY resource, kept_ms DESC, commit_id DESC`,
		project, environment)
	if err != nil {
		return nil, err
	}
	var out []client.Identity
	var resource, commit, last string
	reached, rank := false, 0
	for rows.Next(&resource, &commit) {
		if resource != last {
			last, reached, rank = resource, false, 0
		}
		if !reached {
			if commit != l.runs[resource] {
				continue
			}
			reached = true
		}
		id := client.Identity{Project: project, Environment: environment, Resource: resource, Commit: commit}
		if rank >= l.versions && !l.deployed[build{resource, commit}] && id != keeping {
			out = append(out, id)
		}
		rank++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return out, nil
}

// prune drops what doomed names, and is what it dropped.
func (l limits) prune(ctx context.Context, tx *boost.Tx, project, environment string, keeping client.Identity) ([]client.Identity, error) {
	drop, err := l.doomed(ctx, tx, project, environment, keeping)
	if err != nil {
		return nil, err
	}
	for _, id := range drop {
		if _, err := tx.Exec(ctx, `DELETE FROM artifacts WHERE project = ? AND environment = ? AND resource = ? AND commit_id = ?`,
			id.Project, id.Environment, id.Resource, id.Commit); err != nil {
			return nil, err
		}
	}
	return drop, nil
}

// within refuses a, once kept, taking its environment past l's size. What the
// environment keeps is each root its artifacts name, counted once however many of
// them name it, times the copies and the regions.
func (l limits) within(ctx context.Context, tx *boost.Tx, a client.Artifact) error {
	if l.size <= 0 {
		return nil
	}
	var held int64
	if err := tx.QueryRow(ctx,
		`SELECT coalesce(sum(size), 0) FROM (SELECT max(size) AS size FROM artifacts WHERE project = ? AND environment = ? GROUP BY cid)`,
		a.Project, a.Environment).Scan(&held); err != nil {
		return err
	}
	usage := held * l.copies * l.regions
	if usage <= l.size {
		return nil
	}
	holding, err := l.holding(ctx, tx, a)
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: keeping %s at %s would take %s/%s to %s, past its %s: %s held, %d copies, %d regions; held by %s",
		client.ErrOverSize, l.named(a.Resource), a.Commit, a.Project, a.Environment,
		units.Base2Bytes(usage), units.Base2Bytes(l.size), units.Base2Bytes(held), l.copies, l.regions, holding)
}

// holding names every build of a's environment but a, the largest first, and says
// which a deployment runs.
func (l limits) holding(ctx context.Context, tx *boost.Tx, a client.Artifact) (string, error) {
	rows, err := tx.Query(ctx,
		`SELECT resource, commit_id, size FROM artifacts WHERE project = ? AND environment = ? AND NOT (resource = ? AND commit_id = ?) ORDER BY size DESC, resource, commit_id`,
		a.Project, a.Environment, a.Resource, a.Commit)
	if err != nil {
		return "", err
	}
	var out []string
	var resource, commit string
	var size int64
	for rows.Next(&resource, &commit, &size) {
		s := fmt.Sprintf("%s at %s (%s", l.named(resource), commit, units.Base2Bytes(size))
		if l.deployed[build{resource, commit}] {
			s += ", deployed"
		}
		out = append(out, s+")")
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return "", err
	}
	if len(out) == 0 {
		return "nothing else", nil
	}
	return strings.Join(out, ", "), nil
}

// named is the resource id names as its author wrote it, where what runs declares
// it, and the id otherwise.
func (l limits) named(id string) string {
	if l.project == nil {
		return id
	}
	kind, scope, name, ok := l.project.Locate(id)
	if !ok {
		return id
	}
	return kind + "/" + strings.Join(slices.Concat(scope, []string{name}), "/")
}

// tidies runs a tidy at once and every Repair until the registry closes, beside the
// repair rather than in it: a manifests out of reach delays no copy.
func (s *server) tidies() {
	defer s.wg.Done()
	tick := time.NewTicker(s.timing.Repair)
	defer tick.Stop()
	for {
		if err := s.tidy(s.ctx); err != nil && s.ctx.Err() == nil {
			logger.Warnf("tidy: %v", err)
		}
		select {
		case <-s.ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// tidy drops, in every environment the index names, the builds its limits no longer
// keep: one a keep spared as newer than what ran is counted once a publish runs a
// later one. Only the node writing the index does it, and it writes only what it
// drops.
func (s *server) tidy(ctx context.Context) error {
	if !s.db.Group().IsLeader() {
		return nil
	}
	environments, err := s.index.environments(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range environments {
		l, err := s.limitsOf(ctx, client.Identity{Project: e.project, Environment: e.environment})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, s.index.prune(ctx, e.project, e.environment, l))
	}
	return errors.Join(errs...)
}
