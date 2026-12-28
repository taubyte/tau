package client

import (
	"context"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
)

// Client is the database service as a client on a node reaches it: a node its
// discovery finds serving it, the node itself when it does, which forwards a call to
// the node holding the database.
type Client struct {
	node  taupeer.Node
	reach *rpc.Reacher[*Remote]
}

var _ wasmtier.KVs = (*Client)(nil)

// New is the database service as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, reach: service.Reach(n, Protocol, remotes{})}
}

// At is the database node id.
func (r *Client) At(id libp2ppeer.ID) (*Remote, error) { return remotes{}.Dial(r.node.Host(), id) }

// OpenKV opens nothing: each call reaches the service and names the handle.
func (r *Client) OpenKV(_ context.Context, grant invoke.Grant) (wasmtier.KV, error) {
	ref, err := HandleRef(grant.Handle)
	if err != nil {
		return nil, err
	}
	return reachedKV{reach: r.reach, ref: ref}, nil
}

// Close closes the client r holds.
func (r *Client) Close() error { return r.reach.Close() }

// reachedKV is one database, each call through whichever node answers for the service.
type reachedKV struct {
	reach *rpc.Reacher[*Remote]
	ref   *databasev1.Ref
}

func (k reachedKV) at(c *Remote) *remoteKV { return &remoteKV{svc: c.svc, ref: k.ref} }

func (k reachedKV) Get(ctx context.Context, key string) (out []byte, err error) {
	err = k.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, c *Remote) error {
		out, err = k.at(c).Get(ctx, key)
		return err
	})
	return out, err
}

func (k reachedKV) Put(ctx context.Context, key string, value []byte) error {
	return k.reach.Do(ctx, func(c *Remote) error { return k.at(c).Put(ctx, key, value) })
}

func (k reachedKV) Delete(ctx context.Context, key string) error {
	return k.reach.Do(ctx, func(c *Remote) error { return k.at(c).Delete(ctx, key) })
}

func (k reachedKV) Keys(ctx context.Context, prefix string) (out []string, err error) {
	err = k.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, c *Remote) error {
		out, err = k.at(c).Keys(ctx, prefix)
		return err
	})
	return out, err
}
