package database

import (
	"context"
	"fmt"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
)

// Reached is the database service as the services of an instance reach it: a node
// discovery finds serving it, this one when it does, which forwards a call to the
// node holding the database.
type Reached struct{ reach *rpc.Reacher[*Client] }

var _ wasmtier.KVs = (*Reached)(nil)

// KVsOn is the database service's kv as services on h reach it.
func KVsOn(h service.Host) *Reached {
	return &Reached{reach: service.Reach(h, Protocol, NewClient)}
}

// OpenKV opens nothing: each call reaches the service and names the handle.
func (r *Reached) OpenKV(_ context.Context, grant invoke.Grant) (wasmtier.KV, error) {
	project, environment, id := splitHandle(grant.Handle)
	if project == "" || environment == "" || id == "" {
		return nil, fmt.Errorf("%w: %q", ErrNoID, grant.Handle)
	}
	return reachedKV{reach: r.reach, ref: &databasev1.Ref{Project: project, Environment: environment, Id: id}}, nil
}

// Close closes the client r holds.
func (r *Reached) Close() error { return r.reach.Close() }

// reachedKV is one database, each call through whichever node answers for the service.
type reachedKV struct {
	reach *rpc.Reacher[*Client]
	ref   *databasev1.Ref
}

func (k reachedKV) at(c *Client) *remoteKV { return &remoteKV{svc: c.svc, ref: k.ref} }

func (k reachedKV) Get(ctx context.Context, key string) (out []byte, err error) {
	err = k.reach.Do(ctx, func(c *Client) error {
		out, err = k.at(c).Get(ctx, key)
		return err
	})
	return out, err
}

func (k reachedKV) Put(ctx context.Context, key string, value []byte) error {
	return k.reach.Do(ctx, func(c *Client) error { return k.at(c).Put(ctx, key, value) })
}

func (k reachedKV) Delete(ctx context.Context, key string) error {
	return k.reach.Do(ctx, func(c *Client) error { return k.at(c).Delete(ctx, key) })
}

func (k reachedKV) Keys(ctx context.Context, prefix string) (out []string, err error) {
	err = k.reach.Do(ctx, func(c *Client) error {
		out, err = k.at(c).Keys(ctx, prefix)
		return err
	})
	return out, err
}
