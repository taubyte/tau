package database

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"connectrpc.com/connect"

	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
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
	out := &databasev1.SQLRows{Columns: columns}
	cells := make([]any, len(columns))
	into := make([]any, len(columns))
	for i := range cells {
		into[i] = &cells[i]
	}
	for rows.Next() {
		if err := rows.Scan(into...); err != nil {
			return nil, wire(statement(err))
		}
		for _, cell := range cells {
			out.Values = append(out.Values, ValueOf(cell))
		}
	}
	if err := rows.Err(); err != nil {
		return nil, wire(statement(err))
	}
	return connect.NewResponse(out), nil
}

func (h *handler) SQLExec(ctx context.Context, req *connect.Request[databasev1.SQLRequest]) (*connect.Response[databasev1.SQLOutcome], error) {
	at := addressOf(req.Msg.GetRef())
	conn, err := h.s.sql(ctx, at)
	if err != nil {
		return nil, wire(err)
	}
	outcome, err := conn.Exec(ctx, req.Msg.GetStatement(), argsOf(req.Msg.GetArgs())...)
	if err != nil {
		return nil, wire(statement(err))
	}
	return connect.NewResponse(&databasev1.SQLOutcome{Affected: outcome.Affected, LastInsertId: outcome.LastInsertID}), nil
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
		out[i] = Cell(v)
	}
	return out
}

// Cell is one wire value as Go holds it.
func Cell(v *databasev1.SQLValue) any {
	switch value := v.GetValue().(type) {
	case *databasev1.SQLValue_Text:
		return value.Text
	case *databasev1.SQLValue_Integer:
		return value.Integer
	case *databasev1.SQLValue_Real:
		return value.Real
	case *databasev1.SQLValue_Boolean:
		return value.Boolean
	case *databasev1.SQLValue_Blob:
		return value.Blob
	default:
		return nil
	}
}

// ValueOf is one Go value on the wire. A type the wire has no case for travels as
// its text, a time as RFC 3339.
func ValueOf(v any) *databasev1.SQLValue {
	switch value := v.(type) {
	case nil:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Null{Null: true}}
	case string:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Text{Text: value}}
	case []byte:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Blob{Blob: value}}
	case bool:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Boolean{Boolean: value}}
	case int64:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Integer{Integer: value}}
	case int:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Integer{Integer: int64(value)}}
	case int32:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Integer{Integer: int64(value)}}
	case float64:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Real{Real: value}}
	case float32:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Real{Real: float64(value)}}
	case time.Time:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Text{Text: value.Format(time.RFC3339Nano)}}
	default:
		return &databasev1.SQLValue{Value: &databasev1.SQLValue_Text{Text: fmt.Sprint(value)}}
	}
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
	err = h.s.fenced(at, func() error { return engineError(conn.Put(ctx, req.Msg.GetId(), doc)) })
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
	err = h.s.fenced(at, func() error { return engineError(conn.Delete(ctx, req.Msg.GetId())) })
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
	err = h.s.fenced(at, func() error {
		return engineError(conn.Upsert(ctx, req.Msg.GetId(), req.Msg.GetEmbedding(), meta))
	})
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
	err = h.s.fenced(at, func() error { return engineError(conn.Delete(ctx, req.Msg.GetId())) })
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&databasev1.Empty{}), nil
}
