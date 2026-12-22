package client

import (
	"context"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
)

// Table is manifests as the build service reads and writes it: the publish a
// deploy makes with the reads it makes around it.
type Table interface {
	Publish(ctx context.Context, p Publication) (ObjectID, error)
	Environments(ctx context.Context, project string) ([]string, error)
	Resolve(ctx context.Context, project, environment string) (Pointer, error)
	Object(ctx context.Context, id ObjectID) ([]byte, error)
	Manifest(ctx context.Context, project, environment string) (Manifest, ObjectID, error)
	PublishArtifact(ctx context.Context, a Artifact) error
	ResolveArtifact(ctx context.Context, project, environment, resource string) (Artifact, error)
}

var _ Table = (*Remote)(nil)

// tables dials manifests' table.
type tables struct{}

func (tables) Dial(h host.Host, id libp2ppeer.ID) (Table, error) { return dial(h, id) }

// Reached is manifests' table on the node discovery names for each call, this one
// when it runs manifests.
type Reached struct{ reach *rpc.Reacher[Table] }

var _ Table = (*Reached)(nil)

func (r *Reached) Publish(ctx context.Context, p Publication) (out ObjectID, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, err = t.Publish(ctx, p)
		return err
	})
	return out, err
}

func (r *Reached) Environments(ctx context.Context, project string) (out []string, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, err = t.Environments(ctx, project)
		return err
	})
	return out, err
}

func (r *Reached) Resolve(ctx context.Context, project, environment string) (out Pointer, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, err = t.Resolve(ctx, project, environment)
		return err
	})
	return out, err
}

func (r *Reached) Object(ctx context.Context, id ObjectID) (out []byte, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, err = t.Object(ctx, id)
		return err
	})
	return out, err
}

func (r *Reached) Manifest(ctx context.Context, project, environment string) (out Manifest, id ObjectID, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, id, err = t.Manifest(ctx, project, environment)
		return err
	})
	return out, id, err
}

func (r *Reached) PublishArtifact(ctx context.Context, a Artifact) error {
	return r.reach.Do(ctx, func(t Table) error { return t.PublishArtifact(ctx, a) })
}

func (r *Reached) ResolveArtifact(ctx context.Context, project, environment, resource string) (out Artifact, err error) {
	err = r.reach.Do(ctx, func(t Table) error {
		out, err = t.ResolveArtifact(ctx, project, environment, resource)
		return err
	})
	return out, err
}

// At is the node r last reached, and whether it holds a client to one.
func (r *Reached) At() (libp2ppeer.ID, bool) { return r.reach.At() }

// Close closes the client r holds.
func (r *Reached) Close() error { return r.reach.Close() }
