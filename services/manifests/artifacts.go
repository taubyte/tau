package manifests

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/taubyte/tau/services/manifests/client"
)

// A build of a resource is a row of its own, named by everything that tells it from
// another, and the newest runs:
//
//	a/<project>/<env>/<resource>/<at>/<commit>/<cid>
//
// at is when the node that took the publish took it, zero-padded so byte order is time
// order; the commit and then the cid break a tie. Two builds published at once on two
// nodes are two rows, and once both have arrived every node runs the same one.

const artifactPrefix = "a" + sep

func artifactsOf(project, environment, resource string) string {
	return artifactPrefix + project + sep + environment + sep + resource + sep
}

func artifactKey(a client.Artifact, at uint64) string {
	return artifactsOf(a.Project, a.Environment, a.Resource) + revisionSegment(at) + sep + a.Commit + sep + a.Cid
}

// PublishArtifact points a resource of a deployment at a build of it. Builds the
// region no longer keeps are pruned after, oldest first.
func (r *State) PublishArtifact(ctx context.Context, a client.Artifact) error {
	if err := checkArtifact(a.Project, a.Environment, a.Resource); err != nil {
		return err
	}
	for _, s := range []string{a.Commit, a.Cid} {
		if err := checkName(s, client.ErrNoBuild); err != nil {
			return err
		}
	}
	at := uint64(max(r.clock.Now().UnixNano(), 0))
	if err := r.store.Put(ctx, artifactKey(a, at), nil); err != nil {
		return fmt.Errorf("manifests: publishing %s/%s's %s: %w", a.Project, a.Environment, a.Resource, err)
	}
	if r.kept != nil {
		keep, err := r.kept.Kept(ctx)
		if err == nil {
			err = r.pruneArtifacts(ctx, a.Project, a.Environment, a.Resource, keep)
		}
		if err != nil {
			logger.Warnf("pruning %s/%s's %s: %v", a.Project, a.Environment, a.Resource, err)
		}
	}
	return nil
}

// ResolveArtifact is the build a resource of a deployment runs: the newest published.
func (r *State) ResolveArtifact(ctx context.Context, project, environment, resource string) (client.Artifact, error) {
	if err := checkArtifact(project, environment, resource); err != nil {
		return client.Artifact{}, err
	}
	builds, err := r.builds(ctx, project, environment, resource)
	if err != nil {
		return client.Artifact{}, err
	}
	if len(builds) == 0 {
		return client.Artifact{}, fmt.Errorf("%w: %s/%s's %s", client.ErrNotBuilt, project, environment, resource)
	}
	b := builds[0]
	return client.Artifact{Project: project, Environment: environment, Resource: resource, Commit: b.commit, Cid: b.cid}, nil
}

// buildRow is one row of a resource's builds.
type buildRow struct {
	key, commit, cid string
}

// builds is a resource's rows, newest first. A row that does not parse is left out.
func (r *State) builds(ctx context.Context, project, environment, resource string) ([]buildRow, error) {
	prefix := artifactsOf(project, environment, resource)
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return nil, fmt.Errorf("manifests: reading %s/%s's %s: %w", project, environment, resource, err)
	}
	out := make([]buildRow, 0, len(keys))
	for _, key := range keys {
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		parts := strings.Split(rest, sep)
		if len(parts) != 3 || len(parts[0]) != revisionWidth || parts[1] == "" || parts[2] == "" {
			continue
		}
		out = append(out, buildRow{key: prefix + rest, commit: parts[1], cid: parts[2]})
	}
	slices.SortFunc(out, func(a, b buildRow) int { return strings.Compare(b.key, a.key) })
	return out, nil
}

// pruneArtifacts deletes a resource's builds beyond the newest keep. A later publish
// never writes an earlier row, so a delete races no write.
func (r *State) pruneArtifacts(ctx context.Context, project, environment, resource string, keep int) error {
	if keep < 1 {
		return nil
	}
	builds, err := r.builds(ctx, project, environment, resource)
	if err != nil {
		return err
	}
	for _, b := range builds[min(keep, len(builds)):] {
		if err := r.store.Delete(ctx, b.key); err != nil {
			return fmt.Errorf("manifests: pruning %s/%s's %s: %w", project, environment, resource, err)
		}
	}
	return nil
}

func checkArtifact(project, environment, resource string) error {
	if err := checkName(project, client.ErrNoProject); err != nil {
		return err
	}
	if err := checkName(environment, client.ErrNoEnvironment); err != nil {
		return err
	}
	return checkName(resource, client.ErrNoResource)
}
