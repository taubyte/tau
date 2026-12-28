package builder

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/p2p/rpc"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// publishTries is how many times a publish reads what its environment runs, when
// another publish keeps moving it on.
const publishTries = 5

// errArriving is a pointer whose revision's manifest has not reached the node read:
// a publish built on it would drop what that revision pins.
var errArriving = errors.New("builder: what the environment runs is still arriving")

// made is what a run handed its output: the deployment a configuration push
// compiled, and each artifact a code push kept.
type made struct {
	deployment *manifests.Publication
	stored     []*builderv1.Stored
}

// publish is a run's last task, once everything else in it succeeded: one revision
// of the run's environment, pinning the run's commit for every resource it built. A
// run that could not publish did not succeed, since no worker would run what it
// made. It is a critical zone: a run cancelled before it publishes nothing, and once
// it has begun no cancel stops it.
func (r *Runs) publish(ctx context.Context, h *inHand, w builderclient.Work, m made) (line string, err error) {
	if w.ProjectID == "" || (m.deployment == nil && len(m.stored) == 0) {
		return "", nil
	}
	if r.manifests == nil {
		return "", errors.New("builder: no manifests to publish to")
	}
	err = r.critical(ctx, h, "publishing", func(zone context.Context) error {
		// THE RUN ENDS IN ITS LAST ZONE, so no cancel lands between publishing and the
		// run's answer.
		defer r.letGo(h)
		for tries := 1; ; tries++ {
			line, err = r.revise(zone, w, m)
			// Another publish moved the environment past what this one read, or the network
			// lost a read or the publish itself: read again. A publish that landed before
			// its answer was lost reads back as what this one would publish.
			if (errors.Is(err, manifests.ErrStaleRevision) || errors.Is(err, errArriving) || sendAgain(err)) && tries < publishTries {
				continue
			}
			return err
		}
	})
	return line, err
}

// sendAgain is an answer that says to send the call again, for a call that may have
// reached manifests: one that never did, the table's reach has sent again already,
// for as long as it waits.
func sendAgain(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable && !rpc.Unreached(err)
}

// revise publishes one revision past what the run's environment runs: the deployment
// a configuration push compiled or, for a code push, the one the environment runs,
// either way pinning what it ran with and what this run built. Rows are
// content-addressed, so an unchanged revision moves no pointer.
func (r *Runs) revise(ctx context.Context, w builderclient.Work, m made) (string, error) {
	project, environment := w.ProjectID, w.Environment
	current, err := r.manifests.Resolve(ctx, project, environment)
	published := err == nil
	if err != nil && !errors.Is(err, manifests.ErrNotPublished) {
		return "", fmt.Errorf("builder: reading what %s runs: %w", environment, err)
	}
	var runs manifests.Manifest
	if published {
		runs, _, err = r.manifests.Manifest(ctx, project, environment)
		switch {
		case errors.Is(err, manifests.ErrNotPublished):
			return "", fmt.Errorf("%w: %s at revision %d", errArriving, environment, current.Revision)
		case err != nil:
			return "", fmt.Errorf("builder: reading what %s lists: %w", environment, err)
		}
	}

	var d manifests.Publication
	switch {
	case m.deployment != nil:
		d = *m.deployment
	case !published:
		return "", fmt.Errorf("builder: %s runs nothing for what this push built to run in", environment)
	default:
		if d, err = r.republished(ctx, current, runs); err != nil {
			return "", err
		}
	}
	d.Project, d.Environment = project, environment
	d.Builds = maps.Clone(runs.Builds)
	for _, kept := range m.stored {
		if d.Builds == nil {
			d.Builds = map[string]string{}
		}
		d.Builds[kept.GetResourceId()] = w.CommitSHA
	}

	if published {
		if current.Object == manifests.IDOf(d.Compiled) && slices.Equal(current.Hosts, d.Hosts) && sameViews(runs, d) && maps.Equal(runs.Builds, d.Builds) {
			return fmt.Sprintf("%s unchanged at revision %d (%s)", environment, current.Revision, current.Object), nil
		}
		// Past a manifest whose pointer never moved, too.
		d.Revision = max(current.Revision, runs.Revision) + 1
	} else {
		d.Revision = 1
	}
	id, err := r.manifests.Publish(ctx, d)
	if err != nil {
		return "", fmt.Errorf("builder: publishing %s: %w", environment, err)
	}
	line := fmt.Sprintf("%s published as revision %d (%s)", environment, d.Revision, id)
	if len(m.stored) > 0 {
		line += fmt.Sprintf(", running %s for %d resources", w.CommitSHA, len(m.stored))
	}
	return line, nil
}

// republished is what an environment runs as a publication of it: the same objects,
// views and names, for a code push to publish again with its builds pinned.
func (r *Runs) republished(ctx context.Context, current manifests.Pointer, m manifests.Manifest) (manifests.Publication, error) {
	whole, err := r.manifests.Object(ctx, m.Object)
	if err != nil {
		return manifests.Publication{}, fmt.Errorf("builder: reading what %s runs: %w", m.Environment, err)
	}
	d := manifests.Publication{Compiled: whole, Hosts: current.Hosts}
	if m.Whole {
		return d, nil
	}
	d.Views = make([]manifests.View, 0, len(m.Views))
	for _, destination := range slices.Sorted(maps.Keys(m.Views)) {
		view, err := r.manifests.Object(ctx, m.Views[destination])
		if err != nil {
			return manifests.Publication{}, fmt.Errorf("builder: reading what %s runs in %s: %w", m.Environment, destination, err)
		}
		d.Views = append(d.Views, manifests.View{Destination: destination, Compiled: view, Hosts: m.Hosts[destination]})
	}
	return d, nil
}

// sameViews is whether m lists exactly d's views, so an unchanged push moves no
// pointer while a changed set of destinations does.
func sameViews(m manifests.Manifest, d manifests.Publication) bool {
	if m.Whole != (d.Views == nil) || len(m.Views) != len(d.Views) {
		return false
	}
	for _, v := range d.Views {
		if id, ok := m.Views[v.Destination]; !ok || id != manifests.IDOf(v.Compiled) {
			return false
		}
		if !slices.Equal(m.Hosts[v.Destination], v.Hosts) {
			return false
		}
	}
	return true
}
