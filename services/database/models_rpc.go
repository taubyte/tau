package database

import (
	"context"
	"encoding/json"
	"fmt"

	"connectrpc.com/connect"

	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	dbclient "github.com/taubyte/tau/services/database/client"
	"github.com/taubyte/tau/services/database/model"
)

func (h *handler) SQLQuery(ctx context.Context, req *connect.Request[databasev1.SQLRequest]) (*connect.Response[databasev1.SQLRows], error) {
	conn, err := h.s.sql(ctx, addressOf(req.Msg.GetRef()))
	if err != nil {
		return nil, wire(err)
	}
	rows, err := conn.Query(ctx, req.Msg.GetStatement(), argsOf(req.Msg.GetArgs())...)
	if err != nil {
		return nil, wire(statement(err))
	}
	defer rows.Close()

	columns, err := rows.Columns()
	if err != nil {
		return nil, wire(statement(err))
	}
	values, err := encodeRows(rows, len(columns))
	if err != nil {
		return nil, wire(statement(err))
	}
	return connect.NewResponse(&databasev1.SQLRows{Columns: columns, Values: values}), nil
}

// encodeRows reads every row into its wire values, row-major. A row's values are
// allocated as one block rather than one by one.
func encodeRows(rows model.Rows, width int) ([]*databasev1.SQLValue, error) {
	cells := make([]any, width)
	into := make([]any, width)
	for i := range cells {
		into[i] = &cells[i]
	}
	var out []*databasev1.SQLValue
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return nil, err
		}
		block := make([]databasev1.SQLValue, width)
		for i, cell := range cells {
			dbclient.ValueInto(&block[i], cell)
			out = append(out, &block[i])
		}
	}
	return out, rows.Err()
}

func (h *handler) SQLExec(ctx context.Context, req *connect.Request[databasev1.SQLRequest]) (*connect.Response[databasev1.SQLOutcome], error) {
	at := addressOf(req.Msg.GetRef())
	outcome, err := h.s.exec(ctx, at, req.Msg.GetId(), req.Msg.GetStatement(), argsOf(req.Msg.GetArgs()))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.SQLOutcome{Affected: outcome.Affected, LastInsertId: outcome.LastInsertID}), nil
}

// exec runs a statement that writes. One whose id this node ran answers what that
// one changed instead of running again; one without an id runs every time.
func (s *server) exec(ctx context.Context, at address, id, stmt string, args []any) (model.Outcome, error) {
	if id == "" {
		return s.execNow(ctx, at, stmt, args)
	}
	return s.execs.Do(ctx, at.key()+"/"+id, func(model.Outcome) (model.Outcome, error) {
		return s.execNow(ctx, at, stmt, args)
	})
}

func (s *server) execNow(ctx context.Context, at address, stmt string, args []any) (model.Outcome, error) {
	conn, err := s.sql(ctx, at)
	if err != nil {
		return model.Outcome{}, err
	}
	outcome, err := conn.Exec(ctx, stmt, args...)
	if err != nil {
		return model.Outcome{}, statement(err)
	}
	return outcome, nil
}

// statement marks an error from an open connection as the server's answer: reaching
// it already succeeded, and classifying driver errors is a table that drifts per
// driver.
func statement(err error) error {
	return fmt.Errorf("%w: %s", ErrStatementFailed, err.Error())
}

// argsOf is a statement's arguments as database/sql binds them.
func argsOf(values []*databasev1.SQLValue) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = dbclient.Cell(v)
	}
	return out
}

func (h *handler) DocumentGet(ctx context.Context, req *connect.Request[databasev1.DocumentRequest]) (*connect.Response[databasev1.Document], error) {
	conn, err := h.s.documents(ctx, addressOf(req.Msg.GetRef()))
	if err != nil {
		return nil, wire(err)
	}
	doc, err := conn.Get(ctx, req.Msg.GetId())
	if err != nil {
		return nil, wire(engineError(err))
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, wire(fmt.Errorf("%w: %s", ErrMalformed, err))
	}
	return connect.NewResponse(&databasev1.Document{Document: raw}), nil
}

func (h *handler) DocumentPut(ctx context.Context, req *connect.Request[databasev1.DocumentPutRequest]) (*connect.Response[databasev1.Empty], error) {
	at := addressOf(req.Msg.GetRef())
	doc, err := jsonObject(req.Msg.GetDocument())
	if err != nil {
		return nil, wire(err)
	}
	if doc == nil {
		return nil, wire(fmt.Errorf("%w: an empty document", ErrMalformed))
	}
	conn, err := h.s.documents(ctx, at)
	if err != nil {
		return nil, wire(err)
	}
	err = engineError(conn.Put(ctx, req.Msg.GetId(), doc))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.Empty{}), nil
}

func (h *handler) DocumentDelete(ctx context.Context, req *connect.Request[databasev1.DocumentRequest]) (*connect.Response[databasev1.Empty], error) {
	at := addressOf(req.Msg.GetRef())
	conn, err := h.s.documents(ctx, at)
	if err != nil {
		return nil, wire(err)
	}
	err = engineError(conn.Delete(ctx, req.Msg.GetId()))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.Empty{}), nil
}

// DocumentFind answers a JSON array, empty rather than null when nothing matched.
func (h *handler) DocumentFind(ctx context.Context, req *connect.Request[databasev1.DocumentFindRequest]) (*connect.Response[databasev1.Document], error) {
	filter, err := jsonObject(req.Msg.GetFilter())
	if err != nil {
		return nil, wire(err)
	}
	conn, err := h.s.documents(ctx, addressOf(req.Msg.GetRef()))
	if err != nil {
		return nil, wire(err)
	}
	found, err := conn.Query(ctx, filter)
	if err != nil {
		return nil, wire(engineError(err))
	}
	if found == nil {
		found = []map[string]any{}
	}
	raw, err := json.Marshal(found)
	if err != nil {
		return nil, wire(fmt.Errorf("%w: %s", ErrMalformed, err))
	}
	return connect.NewResponse(&databasev1.Document{Document: raw}), nil
}

func (h *handler) VectorSearch(ctx context.Context, req *connect.Request[databasev1.VectorSearchRequest]) (*connect.Response[databasev1.VectorMatches], error) {
	conn, err := h.s.vectors(ctx, addressOf(req.Msg.GetRef()))
	if err != nil {
		return nil, wire(err)
	}
	found, err := conn.Search(ctx, req.Msg.GetQuery(), int(req.Msg.GetK()))
	if err != nil {
		return nil, wire(engineError(err))
	}
	out := &databasev1.VectorMatches{Matches: make([]*databasev1.VectorMatch, 0, len(found))}
	for _, m := range found {
		match := &databasev1.VectorMatch{Id: m.ID, Score: m.Score}
		if len(m.Meta) > 0 {
			if match.Meta, err = json.Marshal(m.Meta); err != nil {
				return nil, wire(fmt.Errorf("%w: %s", ErrMalformed, err))
			}
		}
		out.Matches = append(out.Matches, match)
	}
	return connect.NewResponse(out), nil
}

func (h *handler) VectorUpsert(ctx context.Context, req *connect.Request[databasev1.VectorUpsertRequest]) (*connect.Response[databasev1.Empty], error) {
	at := addressOf(req.Msg.GetRef())
	meta, err := jsonObject(req.Msg.GetMeta())
	if err != nil {
		return nil, wire(err)
	}
	conn, err := h.s.vectors(ctx, at)
	if err != nil {
		return nil, wire(err)
	}
	err = engineError(conn.Upsert(ctx, req.Msg.GetId(), req.Msg.GetEmbedding(), meta))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.Empty{}), nil
}

func (h *handler) VectorDelete(ctx context.Context, req *connect.Request[databasev1.VectorDeleteRequest]) (*connect.Response[databasev1.Empty], error) {
	at := addressOf(req.Msg.GetRef())
	conn, err := h.s.vectors(ctx, at)
	if err != nil {
		return nil, wire(err)
	}
	err = engineError(conn.Delete(ctx, req.Msg.GetId()))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.Empty{}), nil
}
