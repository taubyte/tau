package manifests

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/taubyte/tau/services/manifests/client"
)

// Kept is how many revisions of a deployment the region keeps, the current one among
// them.
type Kept interface {
	Kept(ctx context.Context) (int, error)
}

// prune deletes the rows of every revision of a deployment older than the newest
// keep: its claims, its destinations, its manifest and its pointer. Each of those
// keys holds its revision, and a later publish never writes an earlier revision, so
// a delete races no write. A compiled object or a view is content-addressed, and a
// later revision can name the same one, so those stay.
func (r *State) prune(ctx context.Context, project, environment string, keep int) error {
	if keep < 1 {
		return nil
	}
	entries, err := r.entriesUnder(ctx, pointersOf(project, environment))
	if err != nil {
		return fmt.Errorf("manifests: reading %s/%s to prune: %w", project, environment, err)
	}
	var (
		kept     int
		previous uint64
	)
	d := client.Deployment{Project: project, Environment: environment}
	for i, e := range entries {
		if i == 0 || e.revision != previous {
			kept++
			previous = e.revision
		}
		if kept <= keep {
			continue
		}
		if err := r.dropRevision(ctx, d, e); err != nil {
			return err
		}
	}
	return nil
}

// dropRevision deletes one revision's rows, its pointer last, so a revision whose
// pointer is still listed has every row it had.
func (r *State) dropRevision(ctx context.Context, d client.Deployment, e entry) error {
	hosts, err := r.pointerHosts(ctx, d, e)
	if err != nil {
		return err
	}
	for _, h := range hosts {
		if err := r.dropClaims(ctx, h, d, e.revision); err != nil {
			return err
		}
	}
	manifests, err := r.entriesUnder(ctx, manifestPrefix+d.Project+sep+d.Environment+sep)
	if err != nil {
		return fmt.Errorf("manifests: reading %s/%s's manifests to prune: %w", d.Project, d.Environment, err)
	}
	for _, m := range manifests {
		if m.revision != e.revision {
			continue
		}
		if err := r.dropManifest(ctx, d, m); err != nil {
			return err
		}
	}
	if err := r.store.Delete(ctx, pointerKey(d.Project, d.Environment, e.revision, e.id)); err != nil {
		return fmt.Errorf("manifests: pruning %s/%s revision %d: %w", d.Project, d.Environment, e.revision, err)
	}
	return nil
}

// dropClaims deletes a revision's claim rows on one name.
func (r *State) dropClaims(ctx context.Context, fqdn string, d client.Deployment, revision uint64) error {
	prefix := claimsOn(fqdn)
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return fmt.Errorf("manifests: reading the claims on %s to prune: %w", fqdn, err)
	}
	for _, key := range keys {
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		owner, c, ok := parseClaim(rest)
		if !ok || owner != d || c.revision != revision {
			continue
		}
		if err := r.store.Delete(ctx, claimKey(fqdn, d.Project, d.Environment, c.revision, c.id, c.at)); err != nil {
			return fmt.Errorf("manifests: pruning a claim on %s: %w", fqdn, err)
		}
	}
	return nil
}

// dropManifest deletes a revision's manifest: its destinations' rows, its own row and
// its body, which names its revision and so is no other's.
func (r *State) dropManifest(ctx context.Context, d client.Deployment, m entry) error {
	body, found, err := r.store.Get(ctx, objectKey(m.id))
	if err != nil {
		return fmt.Errorf("manifests: reading a manifest to prune: %w", err)
	}
	if found {
		decoded, err := decodeManifest(body)
		if err != nil {
			return err
		}
		for dest := range decoded.Views {
			if err := r.store.Delete(ctx, destinationKey(dest, d.Project, d.Environment, m.revision, m.id)); err != nil {
				return fmt.Errorf("manifests: pruning %s's assignment: %w", dest, err)
			}
		}
	}
	if err := r.store.Delete(ctx, manifestKey(d.Project, d.Environment, m.revision, m.id)); err != nil {
		return fmt.Errorf("manifests: pruning a manifest row: %w", err)
	}
	if found {
		if err := r.store.Delete(ctx, objectKey(m.id)); err != nil {
			return fmt.Errorf("manifests: pruning a manifest: %w", err)
		}
	}
	return nil
}

// since is when a deployment has answered on a name, for its next claim to carry:
// ownership is the earliest claim of the run of revisions naming it, and the rows of
// the run's older revisions are pruned. False when it does not answer on it yet.
func (r *State) since(ctx context.Context, fqdn string, d client.Deployment) (uint64, bool, error) {
	prefix := claimsOn(fqdn)
	keys, err := r.store.List(ctx, prefix)
	if err != nil {
		return 0, false, fmt.Errorf("manifests: reading the claims on %s: %w", fqdn, err)
	}
	var held []claimRow
	for _, key := range keys {
		_, rest, found := strings.Cut(key, prefix)
		if !found {
			continue
		}
		if owner, c, ok := parseClaim(rest); ok && owner == d {
			held = append(held, c)
		}
	}
	if len(held) == 0 {
		return 0, false, nil
	}
	at, claims, err := r.claimedSince(ctx, fqdn, d, held)
	if errors.Is(err, errClaimInTransit) || errors.Is(err, client.ErrMalformedPointer) {
		return 0, false, nil
	}
	return at, claims, err
}
