package registry

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/alecthomas/units"
	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/registry/client"
)

// What an environment keeps. Its project says, for the environment, how many builds
// of each resource it keeps and how much they may take, and the region says
// whatever the project does not. Every keep is recorded under those limits, in the
// commit that records it: the builds of each resource past the newest the count
// keeps are dropped, unless the environment's deployment runs one; then what is
// left is counted, and a keep that takes it past the size is refused, which drops
// nothing. A dropped artifact's bytes are let go once no artifact names them.

// deployments is where the registry reads what a deployment runs: manifests,
// through its client.
type deployments interface {
	Manifest(ctx context.Context, project, environment string) (manifests.Manifest, manifests.ObjectID, error)
	Object(ctx context.Context, id manifests.ObjectID) ([]byte, error)
	Close() error
}

// limits is what one environment may keep.
type limits struct {
	// versions is how many builds of each resource are kept, newest first, and size
	// the most they may take; zero is no limit.
	versions int
	size     int64

	// copies is how many registry nodes hold each artifact's bytes, and regions how
	// many regions the environment runs in: what its bytes count times.
	copies, regions int64

	// runs is the commit each resource of the environment's deployment runs, by
	// resource id. What it runs is never dropped.
	runs map[string]string
}

// limitsOf is what the environment id names may keep, read from the region's
// settings and from what manifests says the environment runs. An environment that
// runs nothing yet keeps what the region says.
func (s *server) limitsOf(ctx context.Context, id client.Identity) (limits, error) {
	region, err := s.region.Settings(ctx)
	if err != nil {
		return limits{}, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: the region's settings: %w", err))
	}
	l := limits{
		versions: region.ArtifactVersions,
		size:     region.ArtifactSize,
		copies:   int64(max(1, region.RegistryReplicas)),
		regions:  1,
	}
	m, _, err := s.deployments.Manifest(ctx, id.Project, id.Environment)
	switch {
	case errors.Is(err, manifests.ErrNotPublished):
		return l, nil
	case err != nil:
		return limits{}, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: what %s/%s runs: %w", id.Project, id.Environment, err))
	}
	l.runs = m.Builds
	if !m.Whole {
		l.regions = int64(max(1, len(m.Views)))
	}
	compiled, err := s.deployments.Object(ctx, m.Object)
	if err != nil {
		return limits{}, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: what %s/%s runs: %w", id.Project, id.Environment, err))
	}
	p, err := specs.Load(compiled)
	if err != nil {
		return limits{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("registry: what %s/%s runs: %w", id.Project, id.Environment, err))
	}
	said := p.Artifacts()
	if said.Versions != nil {
		l.versions = int(*said.Versions)
	}
	if said.Size != nil {
		l.size = *said.Size
	}
	return l, nil
}

// prune drops, from the environment a names, each build of a resource past the
// newest l keeps that its deployment does not run, a itself never among them, and
// is what it dropped.
func (l limits) prune(ctx context.Context, tx *boost.Tx, a client.Artifact) ([]client.Identity, error) {
	if l.versions <= 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT resource, commit_id FROM artifacts WHERE project = ? AND environment = ? ORDER BY resource, kept_ms DESC, commit_id DESC`,
		a.Project, a.Environment)
	if err != nil {
		return nil, err
	}
	var drop []client.Identity
	var resource, commit, last string
	rank := 0
	for rows.Next(&resource, &commit) {
		if resource != last {
			last, rank = resource, 0
		}
		id := client.Identity{Project: a.Project, Environment: a.Environment, Resource: resource, Commit: commit}
		if rank >= l.versions && l.runs[resource] != commit && id != a.Identity {
			drop = append(drop, id)
		}
		rank++
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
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
	return fmt.Errorf("%w: keeping %s at %s would take %s/%s to %s, past its %s: %s held, %d copies, %d regions",
		client.ErrOverSize, a.Resource, a.Commit, a.Project, a.Environment,
		units.Base2Bytes(usage), units.Base2Bytes(l.size), units.Base2Bytes(held), l.copies, l.regions)
}
