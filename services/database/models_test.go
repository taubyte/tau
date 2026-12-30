package database

import (
	"context"
	gosql "database/sql"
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
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cm "github.com/taubyte/tau/services/cm/client"
	dbclient "github.com/taubyte/tau/services/database/client"
	"github.com/taubyte/tau/services/database/engines/sql/distributed"
	"github.com/taubyte/tau/services/database/model"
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
	opened []model.Spec
}

func (p *postgresDouble) Name() string        { return "postgres" }
func (p *postgresDouble) Types() []model.Type { return []model.Type{model.SQL} }
func (p *postgresDouble) Open(_ context.Context, spec model.Spec) (model.Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened = append(p.opened, spec)
	return sqlDouble{}, nil
}

func (p *postgresDouble) last() model.Spec {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.opened[len(p.opened)-1]
}

type sqlDouble struct{}

func (sqlDouble) Close() error { return nil }

func (sqlDouble) Query(_ context.Context, statement string, args ...any) (model.Rows, error) {
	if statement == "bad" {
		return nil, errors.New("syntax error")
	}
	return &rowsDouble{columns: []string{"id", "name"}, rows: [][]any{{int64(1), args[0]}, {int64(2), nil}}}, nil
}

func (sqlDouble) Exec(_ context.Context, statement string, _ ...any) (model.Outcome, error) {
	if statement == "bad" {
		return model.Outcome{}, errors.New("constraint")
	}
	return model.Outcome{Affected: 3, LastInsertID: 7}, nil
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

// models is the sql, document and vector models as a worker reaches them, each call
// sent again while it answers Unavailable or never reached the service.
type models struct {
	t       testing.TB
	reached *dbclient.Client
	mn      *peer.Mocknet
	caller  peer.Node
	served  *server
}

func (m models) Query(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Rows, error) {
	return again(m.t, wired{}, func() (wasmtier.Rows, error) { return m.reached.Query(ctx, grant, statement, args) })
}

func (m models) Exec(ctx context.Context, grant invoke.Grant, statement string, args []any) (wasmtier.Outcome, error) {
	return again(m.t, wired{}, func() (wasmtier.Outcome, error) { return m.reached.Exec(ctx, grant, statement, args) })
}

func (m models) OpenDocuments(ctx context.Context, grant invoke.Grant) (wasmtier.Documents, error) {
	docs, err := m.reached.OpenDocuments(ctx, grant)
	if err != nil {
		return nil, err
	}
	return documents{t: m.t, docs: docs}, nil
}

func (m models) OpenVectors(ctx context.Context, grant invoke.Grant) (wasmtier.Vectors, error) {
	vectors, err := m.reached.OpenVectors(ctx, grant)
	if err != nil {
		return nil, err
	}
	return vectorsOf{t: m.t, vectors: vectors}, nil
}

type documents struct {
	t    testing.TB
	docs wasmtier.Documents
}

func (d documents) Get(ctx context.Context, id string) ([]byte, error) {
	return again(d.t, wired{}, func() ([]byte, error) { return d.docs.Get(ctx, id) })
}

func (d documents) Put(ctx context.Context, id string, doc []byte) error {
	return sent(d.t, wired{}, func() error { return d.docs.Put(ctx, id, doc) })
}

func (d documents) Delete(ctx context.Context, id string) error {
	return sent(d.t, wired{}, func() error { return d.docs.Delete(ctx, id) })
}

func (d documents) Find(ctx context.Context, filter []byte) ([]byte, error) {
	return again(d.t, wired{}, func() ([]byte, error) { return d.docs.Find(ctx, filter) })
}

type vectorsOf struct {
	t       testing.TB
	vectors wasmtier.Vectors
}

func (v vectorsOf) Search(ctx context.Context, query []float32, k int) ([]wasmtier.Match, error) {
	return again(v.t, wired{}, func() ([]wasmtier.Match, error) { return v.vectors.Search(ctx, query, k) })
}

func (v vectorsOf) Upsert(ctx context.Context, id string, embedding []float32, meta []byte) error {
	return sent(v.t, wired{}, func() error { return v.vectors.Upsert(ctx, id, embedding, meta) })
}

func (v vectorsOf) Delete(ctx context.Context, id string) error {
	return sent(v.t, wired{}, func() error { return v.vectors.Delete(ctx, id) })
}

// reachedModels is the service serving tau's own engines and a postgres double, and a
// worker reaching it over discovery.
func reachedModels(t *testing.T, secrets Secrets) (models, *postgresDouble) {
	t.Helper()
	postgres := &postgresDouble{}
	return reachedVia(t, secrets, postgres, rpc.Retry{}), postgres
}

// reachedVia is reachedModels with postgres as the engine the sql database is on, and
// the caller waiting as retry says.
func reachedVia(t *testing.T, secrets Secrets, postgres model.Engine, retry rpc.Retry) models {
	t.Helper()
	ctx := t.Context()
	mn := peertest.Net(t)
	reg := registered(t, mn)

	registry := model.NewRegistry()
	require.NoError(t, registerOwn(ctx, registry, model.OneStore(&memRows{})))
	require.NoError(t, registry.Register(ctx, postgres))
	s := serveOn(t, mn, reg, cm.Defaults().Replication,
		withEngines(registry), withHoldings(&says{held: true}), withIdle(time.Hour))
	s.secrets = secrets

	p := mn.Mock(ctx)
	t.Cleanup(p.Close)
	rpc.SetRetry(p, retry)
	servicetest.Meet(t, mn, p, s.node, dbclient.Protocol)
	reached := dbclient.New(p)
	t.Cleanup(func() { reached.Close() })
	return models{t: t, reached: reached, mn: mn, caller: p, served: s}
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
	require.ErrorIs(t, err, dbclient.ErrNoID)
	_, err = reached.Exec(ctx, invoke.Grant{Handle: "shop"}, "select", nil)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

func TestADeclaredCredentialNeedsItsSecret(t *testing.T) {
	ctx := t.Context()
	reached, postgres := reachedModels(t, secretsDouble{value: "only-a-password"})
	_, err := reached.Exec(ctx, grantOf(sqlID), "insert", nil)
	require.NoError(t, err)
	require.Equal(t, "", postgres.last().Credentials.Username)
	require.Equal(t, "only-a-password", postgres.last().Credentials.Password)

	// A SECRET THE VAULT COULD NOT READ IS A RETRY, which is the code a fault answers
	// with too, so only a run the network carried intact says which it was.
	unset, _ := reachedModels(t, secretsDouble{})
	for range attempts(t) {
		faults := faultsOf(unset.mn, unset.caller, unset.served.node)
		seeing(t, unset.served)
		_, err = unset.reached.Exec(ctx, grantOf(sqlID), "insert", nil)
		require.True(t, rpctest.SendAgain(err), "%v", err)
		if faults.none() {
			break
		}
	}
	require.ErrorContains(t, err, "credentials")

	novault, _ := reachedModels(t, nil)
	_, err = novault.Exec(ctx, grantOf(sqlID), "insert", nil)
	require.ErrorContains(t, err, "no vault")
}

func TestADocumentRoundTripsThroughTheDatabaseService(t *testing.T) {
	ctx := t.Context()
	reached, _ := reachedModels(t, nil)

	_, err := reached.OpenDocuments(ctx, invoke.Grant{Handle: "shop"})
	require.ErrorIs(t, err, dbclient.ErrNoID)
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
	require.ErrorIs(t, err, dbclient.ErrNoID)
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
		require.Equal(t, c.out, dbclient.Cell(dbclient.ValueOf(c.in)), "%v", c.in)
	}
	require.Nil(t, dbclient.Cell(&databasev1.SQLValue{}))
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
	require.NoError(t, dbclient.ModelError(nil))
	plain := errors.New("plain")
	require.Equal(t, plain, dbclient.ModelError(plain))
	require.ErrorIs(t, engineError(io.EOF), io.EOF)
}

func TestTheServiceOpensOnlyTheEnginesItsSectionNames(t *testing.T) {
	ctx := t.Context()
	linked := gosql.Drivers()
	defaults := model.NewRegistry()
	require.NoError(t, registerExternal(ctx, defaults, nil, linked))
	require.ElementsMatch(t, []string{"postgres", "mysql"}, defaults.EnginesFor(model.SQL))

	named := model.NewRegistry()
	require.NoError(t, registerExternal(ctx, named, []Database{{Engine: "mysql", Driver: "mysql"}}, linked))
	require.Equal(t, []string{"mysql"}, named.EnginesFor(model.SQL))

	err := registerExternal(ctx, model.NewRegistry(), []Database{{Engine: "postgres", Driver: "nosuch"}}, linked)
	require.ErrorIs(t, err, ErrNoDriver)
	require.ErrorContains(t, err, "nosuch")

	err = registerExternal(ctx, model.NewRegistry(), []Database{{Engine: "mongo", Driver: "mysql"}}, linked)
	require.ErrorContains(t, err, `"mongo" is not an external database engine`)

	// Unlinked defaults are left out, not refused.
	onlyPgx := model.NewRegistry()
	require.NoError(t, registerExternal(ctx, onlyPgx, nil, []string{"pgx"}))
	require.Equal(t, []string{"postgres"}, onlyPgx.EnginesFor(model.SQL))
	require.NoError(t, registerExternal(ctx, model.NewRegistry(), nil, nil))
	twice := model.NewRegistry()
	require.NoError(t, registerExternal(ctx, twice, nil, linked))
	require.Error(t, registerExternal(ctx, twice, nil, linked), "an engine registered twice is refused")
}

func TestSQLIsServedOnlyWithARootAHostAndAPubsub(t *testing.T) {
	ctx := t.Context()
	none, err := registerSQL(ctx, model.NewRegistry(), "", nil, nil)
	require.NoError(t, err)
	require.Nil(t, none)

	node := peertest.Net(t).Mock(ctx)
	t.Cleanup(node.Close)
	registry := model.NewRegistry()
	m, err := registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.NoError(t, err)
	require.NotNil(t, m, "the mesh the service answers anti-entropy from")
	require.Contains(t, registry.EnginesFor(model.SQL), distributed.Name)

	_, err = registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.Error(t, err, "a second sql engine is refused")
}

func TestTauOwnEnginesRegisterOnce(t *testing.T) {
	registry := model.NewRegistry()
	stores := model.OneStore(&memRows{})
	require.NoError(t, registerOwn(t.Context(), registry, stores))
	require.Error(t, registerOwn(t.Context(), registry, stores))
}

// Every engine the vocabulary names is one the database service opens.
func TestEveryDatabaseEngineTheVocabularyNamesIsServed(t *testing.T) {
	ctx := t.Context()
	registry := model.NewRegistry()
	require.NoError(t, registerOwn(ctx, registry, model.OneStore(&memRows{})))
	require.NoError(t, registerExternal(ctx, registry, nil, gosql.Drivers()))
	node := peertest.Net(t).Mock(ctx)
	t.Cleanup(node.Close)
	_, err := registerSQL(ctx, registry, t.TempDir(), node.Host(), node.Messaging())
	require.NoError(t, err)

	// absent is every engine nothing here opens, keyed by model because an engine is
	// not absent everywhere.
	absent := map[string]string{
		"document/mongo": "no document adapter yet; the vocabulary declares the engine and nothing opens one",
	}
	tauEngine := schema.TauEngine()
	var missing []string
	for typ, engines := range schema.DatabaseEngines() {
		for _, engine := range engines {
			served := registry.EnginesFor(model.Type(typ))
			if slices.Contains(served, engine) || engine == tauEngine && slices.Contains(served, distributed.Name) {
				continue
			}
			if _, known := absent[typ+"/"+engine]; known {
				continue
			}
			missing = append(missing, typ+"/"+engine)
		}
	}
	require.Empty(t, missing,
		"the vocabulary names a database engine the database service cannot open: %v. A project declaring it "+
			"compiles, deploys, and answers every query with \"no database engine is registered\".", missing)
}

func TestTheExternalEnginesAreWrittenInTheSection(t *testing.T) {
	var c Config
	require.NoError(t, yaml.Unmarshal([]byte("databases:\n  - engine: postgres\n    driver: pgx\n"), &c))
	require.Equal(t, []Database{{Engine: "postgres", Driver: "pgx"}}, c.Databases)
}

func TestAHandleNamesItsInstance(t *testing.T) {
	ref, err := dbclient.HandleRef(projectID + "/prod/" + documentID)
	require.NoError(t, err)
	require.Empty(t, ref.GetInstance())

	ref, err = dbclient.HandleRef(projectID + "/prod/" + documentID + "/admission")
	require.NoError(t, err)
	require.Equal(t, documentID, ref.GetId())
	require.Equal(t, "admission", ref.GetInstance())

	for _, handle := range []string{"", "shop/prod", "shop/prod/id/", "shop//id", "shop/prod/id/inst/extra"} {
		_, err := dbclient.HandleRef(handle)
		require.ErrorIs(t, err, dbclient.ErrNoID, "%q", handle)
	}
}

// Each instance of a database that holds many is a store of its own.
func TestEachInstanceOfADatabaseIsItsOwnStore(t *testing.T) {
	ctx := t.Context()
	reached, _ := reachedModels(t, nil)

	grant := func(instance string) invoke.Grant {
		g := grantOf(documentID)
		g.Handle += "/" + instance
		return g
	}
	alice, err := reached.OpenDocuments(ctx, grant("alice"))
	require.NoError(t, err)
	bob, err := reached.OpenDocuments(ctx, grant("bob"))
	require.NoError(t, err)

	require.NoError(t, alice.Put(ctx, "a", []byte(`{"owner":"alice"}`)))
	got, err := alice.Get(ctx, "a")
	require.NoError(t, err)
	require.JSONEq(t, `{"owner":"alice"}`, string(got))
	_, err = bob.Get(ctx, "a")
	require.ErrorIs(t, err, wasmtier.ErrNotFound, "bob read alice's instance")
}

// A refusal of the service's own is not one of the tier's arms, though it shares the
// code a miss or a malformed document travels as.
func TestAServiceRefusalIsNotAMissOrAMalformedDocument(t *testing.T) {
	ctx := t.Context()
	reached, _ := reachedModels(t, nil)

	gone, err := reached.OpenDocuments(ctx, grantOf("00000000-0000-0000-0000-0000000000ff"))
	require.NoError(t, err)
	_, err = gone.Get(ctx, "a")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	require.ErrorContains(t, err, ErrNotDeclared.Error())
	require.NotErrorIs(t, err, wasmtier.ErrNotFound)

	for _, own := range []error{ErrNoProject, ErrNoEnvironment, dbclient.ErrNoID, ErrNoKey, ErrNotDeclared} {
		back := dbclient.ModelError(wire(own))
		require.NotErrorIs(t, back, wasmtier.ErrNotFound, "%v", own)
		require.NotErrorIs(t, back, wasmtier.ErrMalformed, "%v", own)
	}
	type armCase struct{ sent, tier error }
	for _, c := range []armCase{
		{ErrNotSet, wasmtier.ErrNotFound},
		{ErrMalformed, wasmtier.ErrMalformed},
		{ErrStatementFailed, wasmtier.ErrStatementFailed},
		{ErrWrongWidth, wasmtier.ErrWrongWidth},
	} {
		require.ErrorIs(t, dbclient.ModelError(wire(c.sent)), c.tier, "%v", c.sent)
	}
}

// wideRows is n rows of ten integer columns.
func wideRows(n int) *rowsDouble {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i), int64(1), int64(2), int64(3), int64(4), int64(5), int64(6), int64(7), int64(8), int64(9)}
	}
	return &rowsDouble{columns: make([]string, 10), rows: rows}
}

func TestARowsValuesAreOneBlockEach(t *testing.T) {
	values, err := encodeRows(wideRows(3), 10)
	require.NoError(t, err)
	require.Len(t, values, 30)
	require.Equal(t, int64(1), dbclient.Cell(values[10]))
	require.Equal(t, int64(2), dbclient.Cell(values[12]))
	require.Equal(t, int64(9), dbclient.Cell(values[29]))

	// Per row: one block of values and one oneof wrapper per cell; the rest is the
	// slice of results growing.
	allocs := testing.AllocsPerRun(20, func() {
		if _, err := encodeRows(wideRows(100), 10); err != nil {
			t.Fatal(err)
		}
	})
	fixture := testing.AllocsPerRun(20, func() { wideRows(100) })
	require.Less(t, allocs-fixture, float64(100*(1+10)+40), "encoding 100 rows of 10")
}

func BenchmarkEncodeRows(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		rows := wideRows(10_000)
		b.StartTimer()
		if _, err := encodeRows(rows, 10); err != nil {
			b.Fatal(err)
		}
	}
}
