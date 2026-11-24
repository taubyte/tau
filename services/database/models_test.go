package database

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/database/engines/sql/distributed"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/cm/settings"
)

// memRows is one in-memory store for every database, for tau's own engines.
type memRows struct {
	mu   sync.Mutex
	rows map[string][]byte
}

func (m *memRows) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.rows[key]
	return v, ok, nil
}

func (m *memRows) Put(_ context.Context, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows == nil {
		m.rows = map[string][]byte{}
	}
	m.rows[key] = value
	return nil
}

func (m *memRows) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, key)
	return nil
}

func (m *memRows) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.rows {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

// postgresDouble stands in for a postgres server: a query answers two rows, a
// statement "bad" is refused, and the spec it was opened with is kept.
type postgresDouble struct {
	mu     sync.Mutex
	opened []database.Spec
}

func (p *postgresDouble) Name() string           { return "postgres" }
func (p *postgresDouble) Types() []database.Type { return []database.Type{database.SQL} }
func (p *postgresDouble) Open(_ context.Context, spec database.Spec) (database.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened = append(p.opened, spec)
	return sqlDouble{}, nil
}

func (p *postgresDouble) last() database.Spec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opened[len(p.opened)-1]
}

type sqlDouble struct{}

func (sqlDouble) Close() error { return nil }

func (sqlDouble) Query(_ context.Context, statement string, args ...any) (database.Rows, error) {
	if statement == "bad" {
		return nil, errors.New("syntax error")
	}
	return &rowsDouble{columns: []string{"id", "name"}, rows: [][]any{{int64(1), args[0]}, {int64(2), nil}}}, nil
}

func (sqlDouble) Exec(_ context.Context, statement string, _ ...any) (database.Outcome, error) {
	if statement == "bad" {
		return database.Outcome{}, errors.New("constraint")
	}
	return database.Outcome{Affected: 3, LastInsertID: 7}, nil
}

type rowsDouble struct {
	columns []string
	rows    [][]any
	at      int
}

func (r *rowsDouble) Next() bool                 { r.at++; return r.at <= len(r.rows) }
func (r *rowsDouble) Columns() ([]string, error) { return r.columns, nil }
func (r *rowsDouble) Err() error                 { return nil }
func (r *rowsDouble) Close() error               { return nil }
func (r *rowsDouble) Scan(dest ...any) error {
	for i, v := range r.rows[r.at-1] {
		*dest[i].(*any) = v
	}
	return nil
}

// secretsDouble answers one secret.
type secretsDouble struct{ value string }

func (s secretsDouble) Secret(context.Context, string, string, string) (string, error) {
	if s.value == "" {
		return "", errors.New("not set")
	}
	return s.value, nil
}

// reachedModels is the service serving tau's own engines and a postgres double, and a
// worker reaching it over discovery.
func reachedModels(t *testing.T, secrets Secrets) (*Reached, *postgresDouble) {
	t.Helper()
	ctx := t.Context()
	mn := peertest.Net(t)
	reg := registered(t, mn)

	registry := database.NewRegistry()
	require.NoError(t, registerOwn(ctx, registry, database.OneStore(&memRows{})))
	postgres := &postgresDouble{}
	require.NoError(t, registry.Register(ctx, postgres))
	s, _ := serveOn(t, mn, reg, settings.Defaults().Replication,
		withEngines(registry), withHoldings(&says{held: true}), withIdle(time.Hour))
	s.secrets = secrets

	found := &network{}
	found.set(Protocol, s.host.ID())
	p := mn.Mock(ctx)
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	caller := &machine{Node: p, Served: service.NewServed(p.Host(), found, rpc.Retry{For: 50 * time.Millisecond}), root: t.TempDir(), sections: map[string]func(any) error{}}
	reached := KVsOn(as{machine: caller, name: "worker"})
	t.Cleanup(func() { reached.Close() })
	return reached, postgres
}

func grantOf(id string) invoke.Grant {
	return invoke.Grant{Kind: "database", Handle: projectID + "/prod/" + id}
}

func TestASQLStatementTravelsTypedToTheDatabaseService(t *testing.T) {
	ctx := t.Context()
	reached, postgres := reachedModels(t, secretsDouble{value: "app:hunter2"})

	rows, err := reached.Query(ctx, grantOf(sqlID), "select", []any{"alice"})
	require.NoError(t, err)
	require.Equal(t, []string{"id", "name"}, rows.Columns)
	require.Equal(t, []any{int64(1), "alice", int64(2), nil}, rows.Values)

	outcome, err := reached.Exec(ctx, grantOf(sqlID), "insert", []any{int64(1), 2.5, true, []byte("b"), nil})
	require.NoError(t, err)
	require.Equal(t, wasmtier.Outcome{Affected: 3, LastInsertID: 7}, outcome)

	// The declaration names the server; the caller never described it.
	spec := postgres.last()
	require.Equal(t, "db.example.com:5432", spec.Address)
	require.Equal(t, "app", spec.Credentials.Username)
	require.Equal(t, "hunter2", spec.Credentials.Password)

	// THE SERVER'S "NO" IS THE TIER'S STATEMENT FAILURE, not an outage.
	_, err = reached.Query(ctx, grantOf(sqlID), "bad", nil)
	require.ErrorIs(t, err, wasmtier.ErrStatementFailed)
	_, err = reached.Exec(ctx, grantOf(sqlID), "bad", nil)
	require.ErrorIs(t, err, wasmtier.ErrStatementFailed)

	// A kv reached as sql is the caller's mistake.
	_, err = reached.Query(ctx, grantOf(kvID), "select", nil)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	// A raft database is kept for kv alone.
	_, err = reached.Query(ctx, grantOf(raftID), "select", nil)
	require.Error(t, err)

	_, err = reached.Query(ctx, invoke.Grant{Handle: "shop"}, "select", nil)
	require.ErrorIs(t, err, ErrNoID)
	_, err = reached.Exec(ctx, invoke.Grant{Handle: "shop"}, "select", nil)
	require.ErrorIs(t, err, ErrNoID)
}

func TestADeclaredCredentialNeedsItsSecret(t *testing.T) {
	ctx := t.Context()
	reached, postgres := reachedModels(t, secretsDouble{value: "only-a-password"})
	_, err := reached.Exec(ctx, grantOf(sqlID), "insert", nil)
	require.NoError(t, err)
	require.Equal(t, "", postgres.last().Credentials.Username)
	require.Equal(t, "only-a-password", postgres.last().Credentials.Password)

	unset, _ := reachedModels(t, secretsDouble{})
	_, err = unset.Exec(ctx, grantOf(sqlID), "insert", nil)
	require.ErrorContains(t, err, "credentials")

	novault, _ := reachedModels(t, nil)
	_, err = novault.Exec(ctx, grantOf(sqlID), "insert", nil)
	require.ErrorContains(t, err, "no vault")
}

func TestADocumentRoundTripsThroughTheDatabaseService(t *testing.T) {
	ctx := t.Context()
	reached, _ := reachedModels(t, nil)

	_, err := reached.OpenDocuments(ctx, invoke.Grant{Handle: "shop"})
	require.ErrorIs(t, err, ErrNoID)
	docs, err := reached.OpenDocuments(ctx, grantOf(documentID))
	require.NoError(t, err)

	_, err = docs.Get(ctx, "a")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorIs(t, docs.Put(ctx, "a", []byte("not json")), wasmtier.ErrMalformed)
	require.ErrorIs(t, docs.Put(ctx, "a", nil), wasmtier.ErrMalformed)

	require.NoError(t, docs.Put(ctx, "a", []byte(`{"name":"alice"}`)))
	got, err := docs.Get(ctx, "a")
	require.NoError(t, err)
	require.JSONEq(t, `{"name":"alice"}`, string(got))

	found, err := docs.Find(ctx, nil)
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"alice"}]`, string(found))
	found, err = docs.Find(ctx, []byte(`{"name":"bob"}`))
	require.NoError(t, err)
	require.JSONEq(t, `[]`, string(found))
	_, err = docs.Find(ctx, []byte("{"))
	require.ErrorIs(t, err, wasmtier.ErrMalformed)

	require.NoError(t, docs.Delete(ctx, "a"))
	_, err = docs.Get(ctx, "a")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

	// A sql database reached as documents is the caller's mistake.
	wrong, err := reached.OpenDocuments(ctx, grantOf(sqlID))
	require.NoError(t, err)
	_, err = wrong.Get(ctx, "a")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.Error(t, wrong.Put(ctx, "a", []byte(`{}`)))
	require.Error(t, wrong.Delete(ctx, "a"))
	_, err = wrong.Find(ctx, nil)
	require.Error(t, err)
}

func TestAVectorRoundTripsThroughTheDatabaseService(t *testing.T) {
	ctx := t.Context()
	reached, _ := reachedModels(t, nil)

	_, err := reached.OpenVectors(ctx, invoke.Grant{Handle: "shop"})
	require.ErrorIs(t, err, ErrNoID)
	vectors, err := reached.OpenVectors(ctx, grantOf(vectorID))
	require.NoError(t, err)

	wide := make([]float32, 1536)
	wide[0] = 1
	require.ErrorIs(t, vectors.Upsert(ctx, "a", []float32{1}, nil), wasmtier.ErrWrongWidth)
	require.ErrorIs(t, vectors.Upsert(ctx, "a", wide, []byte("[")), wasmtier.ErrMalformed)
	require.NoError(t, vectors.Upsert(ctx, "a", wide, []byte(`{"title":"one"}`)))
	require.NoError(t, vectors.Upsert(ctx, "b", wide, nil))

	matches, err := vectors.Search(ctx, wide, 5)
	require.NoError(t, err)
	require.Len(t, matches, 2)
	ids := []string{matches[0].ID, matches[1].ID}
	require.ElementsMatch(t, []string{"a", "b"}, ids)
	for _, m := range matches {
		if m.ID == "a" {
			require.JSONEq(t, `{"title":"one"}`, string(m.Meta))
		} else {
			require.Empty(t, m.Meta)
		}
	}

	require.NoError(t, vectors.Delete(ctx, "a"))
	matches, err = vectors.Search(ctx, wide, 5)
	require.NoError(t, err)
	require.Len(t, matches, 1)

	wrong, err := reached.OpenVectors(ctx, grantOf(kvID))
	require.NoError(t, err)
	_, err = wrong.Search(ctx, wide, 1)
	require.Error(t, err)
	require.Error(t, wrong.Delete(ctx, "a"))
}

func TestAValueCrossesTheWireAsItself(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	type testCase struct {
		in, out any
	}
	for _, c := range []testCase{
		{nil, nil},
		{"text", "text"},
		{[]byte("blob"), []byte("blob")},
		{true, true},
		{int64(7), int64(7)},
		{7, int64(7)},
		{int32(7), int64(7)},
		{2.5, 2.5},
		{float32(2.5), 2.5},
		{when, when.Format(time.RFC3339Nano)},
		{struct{ A int }{1}, "{1}"},
	} {
		require.Equal(t, c.out, Cell(ValueOf(c.in)), "%v", c.in)
	}
	require.Nil(t, Cell(&databasev1.SQLValue{}))
}

func TestTheModelsRefusalsHaveTheirOwnCodes(t *testing.T) {
	type testCase struct {
		err  error
		want connect.Code
	}
	for _, c := range []testCase{
		{ErrStatementFailed, connect.CodeAborted},
		{ErrMalformed, connect.CodeInvalidArgument},
		{ErrWrongWidth, connect.CodeOutOfRange},
		{ErrNoSecrets, connect.CodeFailedPrecondition},
	} {
		require.Equal(t, c.want, connect.CodeOf(wire(c.err)), "%v", c.err)
	}
	require.NoError(t, modelError(nil))
	plain := errors.New("plain")
	require.Equal(t, plain, modelError(plain))
	require.ErrorIs(t, engineError(io.EOF), io.EOF)
}

func TestTheServiceOpensOnlyTheEnginesItsSectionNames(t *testing.T) {
	ctx := t.Context()
	defaults := database.NewRegistry()
	require.NoError(t, registerExternal(ctx, defaults, nil))
	require.ElementsMatch(t, []string{"postgres", "mysql"}, defaults.EnginesFor(database.SQL))

	named := database.NewRegistry()
	require.NoError(t, registerExternal(ctx, named, []Database{{Engine: "mysql", Driver: "mysql"}}))
	require.Equal(t, []string{"mysql"}, named.EnginesFor(database.SQL))

	err := registerExternal(ctx, database.NewRegistry(), []Database{{Engine: "postgres", Driver: "nosuch"}})
	require.ErrorIs(t, err, ErrNoDriver)
	require.ErrorContains(t, err, "nosuch")

	err = registerExternal(ctx, database.NewRegistry(), []Database{{Engine: "mongo", Driver: "mysql"}})
	require.ErrorContains(t, err, `"mongo" is not an external database engine`)

	// Unlinked defaults are left out, not refused.
	require.NoError(t, registerExternal(ctx, database.NewRegistry(), nil))
	twice := database.NewRegistry()
	require.NoError(t, registerExternal(ctx, twice, nil))
	require.Error(t, registerExternal(ctx, twice, nil), "an engine registered twice is refused")
}

func TestSQLIsServedOnlyWithARootAHostAndAPubsub(t *testing.T) {
	ctx := t.Context()
	none, err := registerSQL(ctx, database.NewRegistry(), "", nil, nil)
	require.NoError(t, err)
	require.Nil(t, none)

	node := peertest.Net(t).Mock(ctx)
	t.Cleanup(node.Close)
	registry := database.NewRegistry()
	mesh, err := registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.NoError(t, err)
	t.Cleanup(func() { mesh.Close() })
	require.Contains(t, registry.EnginesFor(database.SQL), distributed.Name)

	_, err = registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.Error(t, err, "a second sql engine is refused")
}

func TestTauOwnEnginesRegisterOnce(t *testing.T) {
	registry := database.NewRegistry()
	stores := database.OneStore(&memRows{})
	require.NoError(t, registerOwn(t.Context(), registry, stores))
	require.Error(t, registerOwn(t.Context(), registry, stores))
}

// Every engine the vocabulary names is one the database service opens.
func TestEveryDatabaseEngineTheVocabularyNamesIsServed(t *testing.T) {
	ctx := t.Context()
	registry := database.NewRegistry()
	require.NoError(t, registerOwn(ctx, registry, database.OneStore(&memRows{})))
	require.NoError(t, registerExternal(ctx, registry, nil))
	node := peertest.Net(t).Mock(ctx)
	t.Cleanup(node.Close)
	mesh, err := registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.NoError(t, err)
	t.Cleanup(func() { mesh.Close() })

	// absent is every engine nothing here opens, keyed by model because an engine is
	// not absent everywhere.
	absent := map[string]string{
		"document/mongo": "no document adapter yet; the vocabulary declares the engine and nothing opens one",
	}
	tauEngine := schema.TauEngine()
	var missing []string
	for model, engines := range schema.DatabaseEngines() {
		for _, engine := range engines {
			served := registry.EnginesFor(database.Type(model))
			if slices.Contains(served, engine) || engine == tauEngine && slices.Contains(served, distributed.Name) {
				continue
			}
			if _, known := absent[model+"/"+engine]; known {
				continue
			}
			missing = append(missing, model+"/"+engine)
		}
	}
	require.Empty(t, missing,
		"the vocabulary names a database engine the database service cannot open: %v. A project declaring it "+
			"compiles, deploys, and answers every query with \"no database engine is registered\".", missing)
}
