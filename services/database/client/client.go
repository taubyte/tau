// Package client is how other services reach the database service.
package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/proto/codec"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/database/v1/databasev1connect"
)

// Protocol is the libp2p protocol id the database service listens on, walked off the
// schema.
var Protocol = rpc.Protocol(databasev1connect.DatabaseServiceName)

// ErrNoID is a database address with no database id.
var ErrNoID = errors.New("database: no database id")

// Client satisfies the tier's KVs seam by asking the database service, so a worker
// need not hold databases: the guest calls kv::get as before and the bytes come from
// the node owning the engine. Only the grant's handle is sent; the service reads the
// declaration itself, so a worker cannot describe a database into something else.

// Remote is one database node. Which node holds an engine is the caller's routing
// question.
type Remote struct {
	conn *rpc.Client
	svc  databasev1connect.DatabaseServiceClient
}

// remotes dials database nodes.
type remotes struct{}

func (remotes) Dial(h host.Host, at libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: conn, svc: databasev1connect.NewDatabaseServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

func (c *Remote) Close() error { c.conn.Close(); return nil }

var _ wasmtier.KVs = (*Remote)(nil)

// OpenKV answers the tier's seam. It opens nothing: every operation names the handle.
func (c *Remote) OpenKV(_ context.Context, grant invoke.Grant) (wasmtier.KV, error) {
	ref, err := HandleRef(grant.Handle)
	if err != nil {
		return nil, err
	}
	return &remoteKV{svc: c.svc, ref: ref}, nil
}

// remoteKV is one database, addressed per call.
type remoteKV struct {
	svc databasev1connect.DatabaseServiceClient
	ref *databasev1.Ref
}

func (r *remoteKV) Get(ctx context.Context, key string) ([]byte, error) {
	out, err := r.svc.KVGet(ctx, connect.NewRequest(&databasev1.KVGetRequest{Ref: r.ref, Key: key}))
	if err != nil {
		return nil, TierError(err)
	}
	return out.Msg.GetValue(), nil
}

func (r *remoteKV) Put(ctx context.Context, key string, value []byte) error {
	_, err := r.svc.KVPut(ctx, connect.NewRequest(&databasev1.KVPutRequest{Ref: r.ref, Key: key, Value: value}))
	return TierError(err)
}

func (r *remoteKV) Delete(ctx context.Context, key string) error {
	_, err := r.svc.KVDelete(ctx, connect.NewRequest(&databasev1.KVDeleteRequest{Ref: r.ref, Key: key}))
	return TierError(err)
}

// Keys pages until the service says there are no more, because the tier's seam
// asks for every key under a prefix and the wire deliberately pages.
func (r *remoteKV) Keys(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	after := ""
	for {
		page, err := r.svc.KVList(ctx, connect.NewRequest(&databasev1.KVListRequest{
			Ref: r.ref, Prefix: prefix, After: after,
		}))
		if err != nil {
			return nil, TierError(err)
		}

		keys := page.Msg.GetKeys()
		out = append(out, keys...)
		if !page.Msg.GetMore() || len(keys) == 0 {
			return out, nil
		}
		after = keys[len(keys)-1]
	}
}

// TierError turns a wire status back into the tier ABI's error, so a guest sees the
// same arm whether the engine is local or remote. It is the service's table read
// back.
func TierError(err error) error {
	if err == nil {
		return nil
	}
	// A miss is the one arm the ABI names, so it is the one translated; everything else
	// passes through with the service's own sentence.
	if connect.CodeOf(err) == connect.CodeNotFound {
		return fmt.Errorf("%w: %s", wasmtier.ErrNotFound, err)
	}
	return err
}

// HandleRef takes a grant's handle apart: `<project>/<env>/<id>`, and a fourth
// segment naming the instance when the database holds many.
func HandleRef(handle string) (*databasev1.Ref, error) {
	parts := strings.Split(handle, "/")
	if len(parts) < 3 || len(parts) > 4 || slices.Contains(parts, "") {
		return nil, fmt.Errorf("%w: %q", ErrNoID, handle)
	}
	ref := &databasev1.Ref{Project: parts[0], Environment: parts[1], Id: parts[2]}
	if len(parts) == 4 {
		ref.Instance = parts[3]
	}
	return ref, nil
}
