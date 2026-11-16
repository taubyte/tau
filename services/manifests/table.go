package manifests

import (
	"context"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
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
}

var (
	_ Table = (*State)(nil)
	_ Table = (*Client)(nil)
)

// DialTable is a client of manifests at id, as its table.
func DialTable(h host.Host, id libp2ppeer.ID) (Table, error) { return NewClient(h, id) }

// Reached is manifests' table as the services of an instance reach it: the node
// discovery names for each call, this one when it runs manifests.
type Reached struct{ reach *rpc.Reacher[Table] }

var _ Table = (*Reached)(nil)

// TableOn is manifests' table as services on h reach it.
func TableOn(h service.Host) *Reached {
	return &Reached{reach: service.Reach(h, Protocol, DialTable)}
}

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

// At is the node r last reached, and whether it holds a client to one.
func (r *Reached) At() (libp2ppeer.ID, bool) { return r.reach.At() }

// Close closes the client r holds.
func (r *Reached) Close() error { return r.reach.Close() }
