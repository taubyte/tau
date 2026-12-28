package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
)

// The sql, document and vector models as a worker reaches them: each call names the
// grant's database and goes to whichever node answers for the service.

var (
	_ wasmtier.SQL            = (*Client)(nil)
	_ wasmtier.DocumentStores = (*Client)(nil)
	_ wasmtier.VectorStores   = (*Client)(nil)
)

func refOf(grant invoke.Grant) (*databasev1.Ref, error) { return HandleRef(grant.Handle) }

// Query runs a statement that reads.
func (r *Client) Query(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Rows, error) {
	req, err := sqlRequest(grant, statement, args)
	if err != nil {
		return wasmtier.Rows{}, err
	}
	var out *databasev1.SQLRows
	err = r.reach.Do(ctx, func(c *Remote) error {
		res, err := c.svc.SQLQuery(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		out = res.Msg
		return nil
	})
	if err != nil {
		return wasmtier.Rows{}, ModelError(err)
	}
	rows := wasmtier.Rows{Columns: out.GetColumns(), Values: make([]any, len(out.GetValues()))}
	for i, v := range out.GetValues() {
		rows.Values[i] = Cell(v)
	}
	return rows, nil
}

// Exec runs a statement that writes and answers what it changed. It asks again,
// under the one id it gives this call, while the answer is lost or Unavailable: the
// node that ran the statement answers a repeat of its id with what it changed. It
// stops when an attempt answers otherwise, the caller goes, or the node's retry bound
// runs out.
func (r *Client) Exec(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Outcome, error) {
	req, err := sqlRequest(grant, statement, args)
	if err != nil {
		return wasmtier.Outcome{}, err
	}
	req.Id = uuid.NewString()

	bound := rpc.RetryOf(r.node).Defaults()
	pause, until := bound.First, time.Now().Add(bound.For)
	for {
		var out *databasev1.SQLOutcome
		err = r.reach.Do(ctx, func(c *Remote) error {
			res, err := c.svc.SQLExec(ctx, connect.NewRequest(req))
			if err != nil {
				return err
			}
			out = res.Msg
			return nil
		})
		if err == nil {
			return wasmtier.Outcome{Affected: out.GetAffected(), LastInsertID: out.GetLastInsertId()}, nil
		}
		if !again(err) || time.Now().Add(pause).After(until) {
			return wasmtier.Outcome{}, ModelError(err)
		}

		wait := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			wait.Stop()
			return wasmtier.Outcome{}, ModelError(err)
		case <-wait.C:
		}
		pause = min(2*pause, bound.Max)
	}
}

// again reports whether a write carrying an id may be asked again: one that never
// reached the service, one whose answer was lost on the way back, or one the service
// answered Unavailable. A write without an id is never asked again after it reached
// the service.
func again(err error) bool {
	if rpc.Unreached(err) {
		return true
	}
	return connect.CodeOf(err) == connect.CodeUnavailable
}

func sqlRequest(grant invoke.Grant, statement string, args []any) (*databasev1.SQLRequest, error) {
	ref, err := refOf(grant)
	if err != nil {
		return nil, err
	}
	req := &databasev1.SQLRequest{Ref: ref, Statement: statement, Args: make([]*databasev1.SQLValue, len(args))}
	for i, arg := range args {
		req.Args[i] = ValueOf(arg)
	}
	return req, nil
}

// OpenDocuments opens nothing: each call names the grant's database.
func (r *Client) OpenDocuments(_ context.Context, grant invoke.Grant) (wasmtier.Documents, error) {
	ref, err := refOf(grant)
	if err != nil {
		return nil, err
	}
	return reachedDocuments{reach: r, ref: ref}, nil
}

type reachedDocuments struct {
	reach *Client
	ref   *databasev1.Ref
}

func (d reachedDocuments) Get(ctx context.Context, id string) (out []byte, err error) {
	err = d.reach.reach.Do(ctx, func(c *Remote) error {
		res, err := c.svc.DocumentGet(ctx, connect.NewRequest(&databasev1.DocumentRequest{Ref: d.ref, Id: id}))
		if err == nil {
			out = res.Msg.GetDocument()
		}
		return err
	})
	return out, ModelError(err)
}

func (d reachedDocuments) Put(ctx context.Context, id string, doc []byte) error {
	return ModelError(d.reach.reach.Do(ctx, func(c *Remote) error {
		_, err := c.svc.DocumentPut(ctx, connect.NewRequest(&databasev1.DocumentPutRequest{Ref: d.ref, Id: id, Document: doc}))
		return err
	}))
}

func (d reachedDocuments) Delete(ctx context.Context, id string) error {
	return ModelError(d.reach.reach.Do(ctx, func(c *Remote) error {
		_, err := c.svc.DocumentDelete(ctx, connect.NewRequest(&databasev1.DocumentRequest{Ref: d.ref, Id: id}))
		return err
	}))
}

func (d reachedDocuments) Find(ctx context.Context, filter []byte) (out []byte, err error) {
	err = d.reach.reach.Do(ctx, func(c *Remote) error {
		res, err := c.svc.DocumentFind(ctx, connect.NewRequest(&databasev1.DocumentFindRequest{Ref: d.ref, Filter: filter}))
		if err == nil {
			out = res.Msg.GetDocument()
		}
		return err
	})
	return out, ModelError(err)
}

// OpenVectors opens nothing: each call names the grant's database.
func (r *Client) OpenVectors(_ context.Context, grant invoke.Grant) (wasmtier.Vectors, error) {
	ref, err := refOf(grant)
	if err != nil {
		return nil, err
	}
	return reachedVectors{reach: r, ref: ref}, nil
}

type reachedVectors struct {
	reach *Client
	ref   *databasev1.Ref
}

func (v reachedVectors) Search(ctx context.Context, query []float32, k int) (out []wasmtier.Match, err error) {
	err = v.reach.reach.Do(ctx, func(c *Remote) error {
		res, err := c.svc.VectorSearch(ctx, connect.NewRequest(&databasev1.VectorSearchRequest{Ref: v.ref, Query: query, K: uint32(k)}))
		if err != nil {
			return err
		}
		out = make([]wasmtier.Match, 0, len(res.Msg.GetMatches()))
		for _, m := range res.Msg.GetMatches() {
			out = append(out, wasmtier.Match{ID: m.GetId(), Score: m.GetScore(), Meta: m.GetMeta()})
		}
		return nil
	})
	return out, ModelError(err)
}

func (v reachedVectors) Upsert(ctx context.Context, id string, embedding []float32, meta []byte) error {
	return ModelError(v.reach.reach.Do(ctx, func(c *Remote) error {
		_, err := c.svc.VectorUpsert(ctx, connect.NewRequest(&databasev1.VectorUpsertRequest{Ref: v.ref, Id: id, Embedding: embedding, Meta: meta}))
		return err
	}))
}

func (v reachedVectors) Delete(ctx context.Context, id string) error {
	return ModelError(v.reach.reach.Do(ctx, func(c *Remote) error {
		_, err := c.svc.VectorDelete(ctx, connect.NewRequest(&databasev1.VectorDeleteRequest{Ref: v.ref, Id: id}))
		return err
	}))
}

// ModelError reads the arm the service named back into the tier's; a refusal naming
// none passes through with the service's own sentence.
func ModelError(err error) error {
	var status *connect.Error
	if !errors.As(err, &status) {
		return err
	}
	switch status.Meta().Get(ArmHeader) {
	case ArmMiss:
		return fmt.Errorf("%w: %s", wasmtier.ErrNotFound, err)
	case ArmStatement:
		return fmt.Errorf("%w: %s", wasmtier.ErrStatementFailed, err)
	case ArmMalformed:
		return fmt.Errorf("%w: %s", wasmtier.ErrMalformed, err)
	case ArmWidth:
		return fmt.Errorf("%w: %s", wasmtier.ErrWrongWidth, err)
	default:
		return err
	}
}
