package database

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/database/v1/databasev1connect"
	dbclient "github.com/taubyte/tau/services/database/client"
	kvengine "github.com/taubyte/tau/services/database/engines/kv"
	"github.com/taubyte/tau/services/database/model"
)

// remote is the database service on another node, as this one forwards to it and
// asks it what it holds.
type remote struct {
	conn *rpc.Client
	svc  databasev1connect.DatabaseServiceClient
}

func dialRemote(h host.Host, at libp2ppeer.ID) (*remote, error) {
	conn, err := rpc.NewClient(h, at, dbclient.Protocol)
	if err != nil {
		return nil, err
	}
	return &remote{conn: conn, svc: databasev1connect.NewDatabaseServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

func (c *remote) Close() error { c.conn.Close(); return nil }

// kv is one database on the node c is, as a model.KVConn for a forward.
// The hop count travels with the call (see forward.go).
func (c *remote) kv(at address, hops int) model.KVConn {
	return &oneKV{svc: c.svc, ref: c.ref(at), hops: hops}
}

// oneKV is one database on another node.
type oneKV struct {
	svc  databasev1connect.DatabaseServiceClient
	ref  *databasev1.Ref
	hops int
}

var _ model.KVConn = (*oneKV)(nil)

// sent marks a request with how far it has come, so the node that answers it
// knows whether it may send it on again.
func (o *oneKV) sent(req interface{ Header() http.Header }) {
	req.Header().Set(hopHeader, strconv.Itoa(o.hops))
}

func (o *oneKV) Get(ctx context.Context, key string) ([]byte, error) {
	req := connect.NewRequest(&databasev1.KVGetRequest{Ref: o.ref, Key: key})
	o.sent(req)
	out, err := o.svc.KVGet(ctx, req)
	if err != nil {
		return nil, refusal(err)
	}
	return out.Msg.GetValue(), nil
}

func (o *oneKV) Put(ctx context.Context, key string, value []byte) error {
	req := connect.NewRequest(&databasev1.KVPutRequest{Ref: o.ref, Key: key, Value: value})
	o.sent(req)
	_, err := o.svc.KVPut(ctx, req)
	return refusal(err)
}

func (o *oneKV) Delete(ctx context.Context, key string) error {
	req := connect.NewRequest(&databasev1.KVDeleteRequest{Ref: o.ref, Key: key})
	o.sent(req)
	_, err := o.svc.KVDelete(ctx, req)
	return refusal(err)
}

// List pages until the node says there are no more.
func (o *oneKV) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	after := ""
	for {
		req := connect.NewRequest(&databasev1.KVListRequest{Ref: o.ref, Prefix: prefix, After: after})
		o.sent(req)
		page, err := o.svc.KVList(ctx, req)
		if err != nil {
			return nil, refusal(err)
		}

		keys := page.Msg.GetKeys()
		out = append(out, keys...)
		if !page.Msg.GetMore() || len(keys) == 0 {
			return out, nil
		}
		after = keys[len(keys)-1]
	}
}

// Watch is not carried over the wire; the engine refuses it too.
func (o *oneKV) Watch(context.Context, string) (<-chan string, error) {
	return nil, kvengine.ErrNoWatch
}

// Close releases nothing: the stream belongs to the remote that made this.
func (o *oneKV) Close() error { return nil }

// refusal is wire() read backwards: a status from another node becomes this
// package's sentinel, carrying the answering node's sentence. Where one code stands
// for two sentinels (NotFound), it picks the one a caller acts on.
func refusal(err error) error {
	if err == nil {
		return nil
	}

	// A gone peer and a peer without this service arrive as Unavailable, like a voter's
	// own refusal; the mark the answering node set tells them apart. A silence wraps
	// ErrNotHere, so a walk over voters continues past it. A stream that died after the
	// call went is no silence: the node may have run it, so it goes back to the caller
	// as the retry it is and is not sent on.
	var status *connect.Error
	if !errors.As(err, &status) || status.Meta().Get(answerHeader) == "" {
		if lost(err) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}

	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return fmt.Errorf("%w: %s", kvengine.ErrNotFound, err)
	case connect.CodeUnimplemented:
		return fmt.Errorf("%w: %s", ErrConsensusUnserved, err)
	case connect.CodeFailedPrecondition:
		return fmt.Errorf("%w: %s", ErrWrongModel, err)
	case connect.CodeInvalidArgument:
		return fmt.Errorf("%w: %s", ErrNoKey, err)
	case connect.CodeResourceExhausted:
		return fmt.Errorf("%w: %s", ErrTooManyResident, err)
	default:
		// Unavailable and everything unnamed are a retry, passed through unchanged.
		return err
	}
}

// lost is a call that reached its node and lost its answer: a failure connect made on
// this side of an open stream, and not one the node sent.
func lost(err error) bool {
	var status *connect.Error
	return errors.As(err, &status) && !connect.IsWireError(err) && !rpc.Unreached(err)
}

// Digest is what the reached node holds for one database, and whether it means to
// keep it: the question a departing node asks its replacements before dropping.
func (c *remote) Digest(ctx context.Context, at address) (keeper, error) {
	out, err := c.svc.KVDigest(ctx, connect.NewRequest(c.ref(at)))
	if err != nil {
		return keeper{}, dbclient.TierError(err)
	}
	return keeper{
		keys:  out.Msg.GetKeys(),
		sum:   out.Msg.GetDigest(),
		held:  out.Msg.GetHeld(),
		keeps: out.Msg.GetKeeps(),
	}, nil
}

// Hold is Digest without the digest: what the repair sweep asks of a co-holder,
// which needs presence rather than proof of convergence.
func (c *remote) Hold(ctx context.Context, at address) (keeper, error) {
	out, err := c.svc.Hold(ctx, connect.NewRequest(c.ref(at)))
	if err != nil {
		return keeper{}, dbclient.TierError(err)
	}
	return keeper{held: out.Msg.GetHeld(), keeps: out.Msg.GetKeeps()}, nil
}

func (c *remote) ref(at address) *databasev1.Ref {
	return &databasev1.Ref{
		Project: at.project, Environment: at.environment, Id: at.id, Instance: at.instance,
	}
}
