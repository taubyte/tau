package database

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
)

// The sql, document and vector models as a worker reaches them: each call names the
// grant's database and goes to whichever node answers for the service.

var (
	_ wasmtier.SQL            = (*Reached)(nil)
	_ wasmtier.DocumentStores = (*Reached)(nil)
	_ wasmtier.VectorStores   = (*Reached)(nil)
)

func refOf(grant invoke.Grant) (*databasev1.Ref, error) {
	project, environment, id := splitHandle(grant.Handle)
	if project == "" || environment == "" || id == "" {
		return nil, fmt.Errorf("%w: %q", ErrNoID, grant.Handle)
	}
	return &databasev1.Ref{Project: project, Environment: environment, Id: id}, nil
}

// Query runs a statement that reads.
func (r *Reached) Query(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Rows, error) {
	req, err := sqlRequest(grant, statement, args)
	if err != nil {
		return wasmtier.Rows{}, err
	}
	var out *databasev1.SQLRows
	err = r.reach.Do(ctx, func(c *Client) error {
		res, err := c.svc.SQLQuery(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		out = res.Msg
		return nil
	})
	if err != nil {
		return wasmtier.Rows{}, modelError(err)
	}
	rows := wasmtier.Rows{Columns: out.GetColumns(), Values: make([]any, len(out.GetValues()))}
	for i, v := range out.GetValues() {
		rows.Values[i] = Cell(v)
	}
	return rows, nil
}

// Exec runs a statement that writes and answers what it changed.
func (r *Reached) Exec(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Outcome, error) {
	req, err := sqlRequest(grant, statement, args)
	if err != nil {
		return wasmtier.Outcome{}, err
	}
	var out *databasev1.SQLOutcome
	err = r.reach.Do(ctx, func(c *Client) error {
		res, err := c.svc.SQLExec(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		out = res.Msg
		return nil
	})
	if err != nil {
		return wasmtier.Outcome{}, modelError(err)
	}
	return wasmtier.Outcome{Affected: out.GetAffected(), LastInsertID: out.GetLastInsertId()}, nil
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
func (r *Reached) OpenDocuments(_ context.Context, grant invoke.Grant) (wasmtier.Documents, error) {
	ref, err := refOf(grant)
	if err != nil {
		return nil, err
	}
	return reachedDocuments{reach: r, ref: ref}, nil
}

type reachedDocuments struct {
	reach *Reached
	ref   *databasev1.Ref
}

func (d reachedDocuments) Get(ctx context.Context, id string) (out []byte, err error) {
	err = d.reach.reach.Do(ctx, func(c *Client) error {
		res, err := c.svc.DocumentGet(ctx, connect.NewRequest(&databasev1.DocumentRequest{Ref: d.ref, Id: id}))
		if err == nil {
			out = res.Msg.GetDocument()
		}
		return err
	})
	return out, modelError(err)
}

func (d reachedDocuments) Put(ctx context.Context, id string, doc []byte) error {
	return modelError(d.reach.reach.Do(ctx, func(c *Client) error {
		_, err := c.svc.DocumentPut(ctx, connect.NewRequest(&databasev1.DocumentPutRequest{Ref: d.ref, Id: id, Document: doc}))
		return err
	}))
}

func (d reachedDocuments) Delete(ctx context.Context, id string) error {
	return modelError(d.reach.reach.Do(ctx, func(c *Client) error {
		_, err := c.svc.DocumentDelete(ctx, connect.NewRequest(&databasev1.DocumentRequest{Ref: d.ref, Id: id}))
		return err
	}))
}

func (d reachedDocuments) Find(ctx context.Context, filter []byte) (out []byte, err error) {
	err = d.reach.reach.Do(ctx, func(c *Client) error {
		res, err := c.svc.DocumentFind(ctx, connect.NewRequest(&databasev1.DocumentFindRequest{Ref: d.ref, Filter: filter}))
		if err == nil {
			out = res.Msg.GetDocument()
		}
		return err
	})
	return out, modelError(err)
}

// OpenVectors opens nothing: each call names the grant's database.
func (r *Reached) OpenVectors(_ context.Context, grant invoke.Grant) (wasmtier.Vectors, error) {
	ref, err := refOf(grant)
	if err != nil {
		return nil, err
	}
	return reachedVectors{reach: r, ref: ref}, nil
}

type reachedVectors struct {
	reach *Reached
	ref   *databasev1.Ref
}

func (v reachedVectors) Search(ctx context.Context, query []float32, k int) (out []wasmtier.Match, err error) {
	err = v.reach.reach.Do(ctx, func(c *Client) error {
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
	return out, modelError(err)
}

func (v reachedVectors) Upsert(ctx context.Context, id string, embedding []float32, meta []byte) error {
	return modelError(v.reach.reach.Do(ctx, func(c *Client) error {
		_, err := c.svc.VectorUpsert(ctx, connect.NewRequest(&databasev1.VectorUpsertRequest{Ref: v.ref, Id: id, Embedding: embedding, Meta: meta}))
		return err
	}))
}

func (v reachedVectors) Delete(ctx context.Context, id string) error {
	return modelError(v.reach.reach.Do(ctx, func(c *Client) error {
		_, err := c.svc.VectorDelete(ctx, connect.NewRequest(&databasev1.VectorDeleteRequest{Ref: v.ref, Id: id}))
		return err
	}))
}

// modelError is rpc.go's table read back into the tier's arms.
func modelError(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return fmt.Errorf("%w: %s", wasmtier.ErrNotFound, err)
	case connect.CodeAborted:
		return fmt.Errorf("%w: %s", wasmtier.ErrStatementFailed, err)
	case connect.CodeInvalidArgument:
		return fmt.Errorf("%w: %s", wasmtier.ErrMalformed, err)
	case connect.CodeOutOfRange:
		return fmt.Errorf("%w: %s", wasmtier.ErrWrongWidth, err)
	default:
		return err
	}
}
