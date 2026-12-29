// Package primitive is this node's side of services/primitives: the reach every
// caller sends, appends and claims through, and the crons reported to the service.
// Named for the service, since `sync` would shadow the standard library. Which arm
// (local service or remote) and where a clock window goes are the composition's.
package primitive

import (
	"context"
	"errors"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitives "github.com/taubyte/tau/services/primitives/client"
)

// Seam is every surface this node reaches the primitives service through: the
// queues, logs and caches the wasm tier asks for, and the claim half the dispatcher
// drives.
//
// IT IS ONE INTERFACE BECAUSE BOTH ARMS ANSWER ALL THREE. The service in this
// process and a stream to one across the swarm each satisfy it, which is what
// makes the choice between them invisible above this line.
type Seam interface {
	wasmtier.Queues
	wasmtier.Logs
	primitives.Consumers
	primitives.Caches
}

// Reach answers which arm to use, now.
//
// ONE METHOD AND NOT p2p/rpc's Reacher, whose At and Close belong to whoever
// decided how the stream is kept and what closes it. What a send needs is the
// answer.
type Reach interface {
	Now(ctx context.Context) (Seam, error)
}

// Backing is the seam every caller on this node holds. Construct it with New.
//
// IT RESOLVES PER CALL rather than at construction, because a node that runs no
// service of its own may see no fleet yet when it is composed, and a service
// that appears later must still be found.
type Backing struct{ reach Reach }

var (
	_ wasmtier.Queues      = (*Backing)(nil)
	_ wasmtier.Logs        = (*Backing)(nil)
	_ primitives.Consumers = (*Backing)(nil)
	_ primitives.Caches    = (*Backing)(nil)
)

// New wires the backing.
//
// reach MAY NOT BE NIL, because a backing with nothing to resolve fails every
// call — and the root has something to hand over even on a node that can reach
// no primitives service at all: that reach refuses, by name, on the first send.
func New(reach Reach) (*Backing, error) {
	if reach == nil {
		return nil, errors.New("primitive: no reach, so no service can be asked")
	}
	return &Backing{reach: reach}, nil
}

func (b *Backing) Send(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.Send(ctx, grant, id, data)
}

func (b *Backing) Start(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.Start(ctx, grant, id, data)
}

func (b *Backing) Claim(ctx context.Context, grant invoke.Grant, max int) ([]primitives.Delivery, error) {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return nil, err
	}
	return seam.Claim(ctx, grant, max)
}

func (b *Backing) Settle(ctx context.Context, grant invoke.Grant, delivery primitives.Delivery, done bool) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.Settle(ctx, grant, delivery, done)
}

func (b *Backing) HandOn(ctx context.Context, to invoke.Grant, from primitives.Delivery, data []byte) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.HandOn(ctx, to, from, data)
}

func (b *Backing) Depth(ctx context.Context, grant invoke.Grant) (out primitives.Depth, err error) {
	err = b.read(ctx, func(ctx context.Context, seam Seam) error {
		out, err = seam.Depth(ctx, grant)
		return err
	})
	return out, err
}

// read is fn on the seam reached now, a call that changes nothing, asked again while
// its answer is a retry.
func (b *Backing) read(ctx context.Context, fn func(context.Context, Seam) error) error {
	return rpc.Retry{}.Repeat(ctx, primitives.Reads{}, func(ctx context.Context) error {
		seam, err := b.reach.Now(ctx)
		if err != nil {
			return err
		}
		return fn(ctx, seam)
	})
}

// Append asks again, with the same id, while the answer is a retry: the log stores an
// id once, so a repeat of an append that did land answers where it landed.
func (b *Backing) Append(ctx context.Context, grant invoke.Grant, id string, data []byte) (string, error) {
	var cursor string
	err := rpc.Retry{}.Repeat(ctx, primitives.Writes{}, func(ctx context.Context) error {
		seam, err := b.reach.Now(ctx)
		if err != nil {
			return err
		}
		cursor, err = seam.Append(ctx, grant, id, data)
		return err
	})
	return cursor, err
}

func (b *Backing) Read(ctx context.Context, grant invoke.Grant, after string, limit uint32) (out []wasmtier.Record, err error) {
	err = b.read(ctx, func(ctx context.Context, seam Seam) error {
		out, err = seam.Read(ctx, grant, after, limit)
		return err
	})
	return out, err
}

func (b *Backing) CacheGet(ctx context.Context, grant invoke.Grant, key string) (out []byte, err error) {
	err = b.read(ctx, func(ctx context.Context, seam Seam) error {
		out, err = seam.CacheGet(ctx, grant, key)
		return err
	})
	return out, err
}

func (b *Backing) CachePut(ctx context.Context, grant invoke.Grant, key string, value []byte) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.CachePut(ctx, grant, key, value)
}

func (b *Backing) CacheDelete(ctx context.Context, grant invoke.Grant, key string) error {
	seam, err := b.reach.Now(ctx)
	if err != nil {
		return err
	}
	return seam.CacheDelete(ctx, grant, key)
}

func (b *Backing) CacheList(ctx context.Context, grant invoke.Grant, prefix string) (out []string, err error) {
	err = b.read(ctx, func(ctx context.Context, seam Seam) error {
		out, err = seam.CacheList(ctx, grant, prefix)
		return err
	})
	return out, err
}
