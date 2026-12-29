package client_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cmclient "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/database"
	dbclient "github.com/taubyte/tau/services/database/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
)

const (
	projectID  = "3f1c2a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b"
	kvID       = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	sqlID      = "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e"
	documentID = "c3d4e5f6-a7b8-4c9d-8e1f-2a3b4c5d6e7f"
	vectorID   = "d4e5f6a7-b8c9-4d0e-9f2a-3b4c5d6e7f80"
)

// compiled is a project holding one database of each model, compiled by tcc as a
// build compiles it.
func compiled(t *testing.T) []byte {
	t.Helper()
	fs := fsys.NewMem()
	for path, doc := range map[string]string{
		"/project.yaml":           "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/database/sessions.yaml": "id: " + kvID + "\nkv:\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
		"/database/orders.yaml":   "id: " + sqlID + "\nsql:\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
		"/database/profiles.yaml": "id: " + documentID + "\ndocument:\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
		"/database/places.yaml":   "id: " + vectorID + "\nvector:\n    dimensions: 3\n    metric: cosine\n    distributed:\n        consensus: crdt\n        size: 64MB\n",
	} {
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	b, err := specs.Encode(mapped)
	require.NoError(t, err)
	return b
}

// serving is a database node reading the project from manifests, and a client on
// another node that finds it by discovery.
func serving(t *testing.T) (*dbclient.Client, *servicetest.Instance) {
	t.Helper()
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	at.Start(t, service.CM, cmmock.New(cmclient.Defaults()).On(at.For(t, service.CM)))
	manifeststest.Serve(t, at).Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	d, err := database.New(at.For(t, service.Database))
	require.NoError(t, err)
	at.Start(t, service.Database, d)

	caller := servicetest.New(t, mn, at)
	servicetest.Finds(t, caller, dbclient.Protocol, at.ID())
	c := dbclient.New(caller)
	t.Cleanup(func() { c.Close() })
	return c, at
}

func grantOf(id string) invoke.Grant {
	return invoke.Grant{Kind: "database", Handle: projectID + "/prod/" + id}
}

// noID is a grant whose handle names no database.
var noID = invoke.Grant{Kind: "database", Handle: "shop"}

func TestAKVIsReachedThroughTheNodeServingIt(t *testing.T) {
	ctx := t.Context()
	c, _ := serving(t)

	kv, err := c.OpenKV(ctx, grantOf(kvID))
	require.NoError(t, err)
	require.NoError(t, kv.Put(ctx, "session:1", []byte("alice")))
	require.NoError(t, kv.Put(ctx, "session:2", []byte("bob")))

	got, err := kv.Get(ctx, "session:1")
	require.NoError(t, err)
	require.Equal(t, []byte("alice"), got)
	keys, err := kv.Keys(ctx, "session:")
	require.NoError(t, err)
	require.Equal(t, []string{"session:1", "session:2"}, keys)

	require.NoError(t, kv.Delete(ctx, "session:1"))
	_, err = kv.Get(ctx, "session:1")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

	_, err = c.OpenKV(ctx, noID)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

// ONE NODE IS REACHED BY ITS ID, and a kv asked of a database of another model is
// the service's refusal, passed through.
func TestOneNodeIsReachedByItsID(t *testing.T) {
	ctx := t.Context()
	c, at := serving(t)
	remote, err := c.At(at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })

	kv, err := remote.OpenKV(ctx, grantOf(kvID))
	require.NoError(t, err)
	require.NoError(t, kv.Put(ctx, "a", []byte("1")))
	got, err := kv.Get(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, []byte("1"), got)
	keys, err := kv.Keys(ctx, "")
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, keys)
	require.NoError(t, kv.Delete(ctx, "a"))
	_, err = kv.Get(ctx, "a")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

	notKV, err := remote.OpenKV(ctx, grantOf(sqlID))
	require.NoError(t, err)
	_, err = notKV.Keys(ctx, "")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.NotErrorIs(t, err, wasmtier.ErrNotFound)

	_, err = remote.OpenKV(ctx, noID)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

func TestASQLStatementTravelsTyped(t *testing.T) {
	ctx := t.Context()
	c, _ := serving(t)
	orders := grantOf(sqlID)

	_, err := c.Exec(ctx, orders, "CREATE TABLE people (id INTEGER PRIMARY KEY, name TEXT, score REAL, photo BLOB, note TEXT)", nil)
	require.NoError(t, err)
	outcome, err := c.Exec(ctx, orders, "INSERT INTO people (id, name, score, photo, note) VALUES (?, ?, ?, ?, ?)",
		[]any{int64(1), "alice", 2.5, []byte("png"), nil})
	require.NoError(t, err)
	require.Equal(t, wasmtier.Outcome{Affected: 1, LastInsertID: 1}, outcome)

	rows, err := c.Query(ctx, orders, "SELECT id, name, score, photo, note FROM people WHERE name = ?", []any{"alice"})
	require.NoError(t, err)
	require.Equal(t, []string{"id", "name", "score", "photo", "note"}, rows.Columns)
	require.Equal(t, []any{int64(1), "alice", 2.5, []byte("png"), nil}, rows.Values)

	_, err = c.Query(ctx, orders, "SELECT nothing FROM nowhere", nil)
	require.ErrorIs(t, err, wasmtier.ErrStatementFailed)
	_, err = c.Exec(ctx, orders, "INSERT INTO nowhere VALUES (1)", nil)
	require.ErrorIs(t, err, wasmtier.ErrStatementFailed)

	_, err = c.Query(ctx, grantOf(kvID), "SELECT 1", nil)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = c.Query(ctx, noID, "SELECT 1", nil)
	require.ErrorIs(t, err, dbclient.ErrNoID)
	_, err = c.Exec(ctx, noID, "SELECT 1", nil)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

// AN EXEC THAT NEVER REACHED THE SERVICE IS ASKED AGAIN under its id until its
// caller goes, rather than answered at the first failure.
func TestAnExecThatNeverReachedTheServiceIsAskedAgain(t *testing.T) {
	mn := peertest.Net(t)
	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	rpc.SetRetry(caller, rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 20 * time.Millisecond})
	servicetest.Gone(t, mn, caller, mn.Mock(t.Context()), dbclient.Protocol)
	c := dbclient.New(caller)
	t.Cleanup(func() { c.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	began := time.Now()
	_, err := c.Exec(ctx, grantOf(sqlID), "INSERT INTO people (id) VALUES (2)", nil)
	require.True(t, rpc.Unreached(err), "%v", err)
	require.GreaterOrEqual(t, time.Since(began), rpc.DefaultRetryFirst, "an exec that never reached the service was not asked again")
}

func TestADocumentIsFoundByItsFields(t *testing.T) {
	ctx := t.Context()
	c, _ := serving(t)

	docs, err := c.OpenDocuments(ctx, grantOf(documentID))
	require.NoError(t, err)
	require.NoError(t, docs.Put(ctx, "alice", []byte(`{"name":"alice","city":"algiers"}`)))
	require.NoError(t, docs.Put(ctx, "bob", []byte(`{"name":"bob","city":"oran"}`)))

	got, err := docs.Get(ctx, "alice")
	require.NoError(t, err)
	require.JSONEq(t, `{"name":"alice","city":"algiers"}`, string(got))
	found, err := docs.Find(ctx, []byte(`{"city":"algiers"}`))
	require.NoError(t, err)
	require.JSONEq(t, `[{"name":"alice","city":"algiers"}]`, string(found))

	require.ErrorIs(t, docs.Put(ctx, "carol", []byte("not json")), wasmtier.ErrMalformed)
	_, err = docs.Find(ctx, []byte("not json"))
	require.ErrorIs(t, err, wasmtier.ErrMalformed)

	require.NoError(t, docs.Delete(ctx, "alice"))
	_, err = docs.Get(ctx, "alice")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

	_, err = c.OpenDocuments(ctx, noID)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

func TestAVectorIsFoundByItsNeighbours(t *testing.T) {
	ctx := t.Context()
	c, _ := serving(t)

	vectors, err := c.OpenVectors(ctx, grantOf(vectorID))
	require.NoError(t, err)
	require.NoError(t, vectors.Upsert(ctx, "north", []float32{0, 1, 0}, []byte(`{"label":"north"}`)))
	require.NoError(t, vectors.Upsert(ctx, "east", []float32{1, 0, 0}, nil))

	matches, err := vectors.Search(ctx, []float32{0, 1, 0}, 1)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, "north", matches[0].ID)
	require.InDelta(t, 1, matches[0].Score, 1e-6)
	require.JSONEq(t, `{"label":"north"}`, string(matches[0].Meta))

	require.ErrorIs(t, vectors.Upsert(ctx, "wide", []float32{1, 2}, nil), wasmtier.ErrWrongWidth)
	_, err = vectors.Search(ctx, []float32{1}, 1)
	require.ErrorIs(t, err, wasmtier.ErrWrongWidth)

	require.NoError(t, vectors.Delete(ctx, "north"))
	matches, err = vectors.Search(ctx, []float32{0, 1, 0}, 1)
	require.NoError(t, err)
	require.Len(t, matches, 1)
	require.Equal(t, "east", matches[0].ID)

	_, err = c.OpenVectors(ctx, noID)
	require.ErrorIs(t, err, dbclient.ErrNoID)
}

// A HANDLE IS THREE SEGMENTS, or four when the database holds many instances.
func TestAHandleNamesADatabaseAndMaybeAnInstance(t *testing.T) {
	ref, err := dbclient.HandleRef("shop/prod/db")
	require.NoError(t, err)
	require.Equal(t, "shop", ref.GetProject())
	require.Equal(t, "prod", ref.GetEnvironment())
	require.Equal(t, "db", ref.GetId())
	require.Empty(t, ref.GetInstance())

	ref, err = dbclient.HandleRef("shop/prod/db/eu")
	require.NoError(t, err)
	require.Equal(t, "eu", ref.GetInstance())

	for _, handle := range []string{"", "shop/prod", "shop//db", "a/b/c/d/e"} {
		_, err := dbclient.HandleRef(handle)
		require.ErrorIs(t, err, dbclient.ErrNoID, "%q", handle)
	}
}

// crossing is a Go value, and what it is once it has crossed the wire.
type crossing struct {
	in, want any
}

// named is a type the wire has no case for.
type named struct{ Who string }

func TestAValueCrossesTheWireAsItsCase(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 30, 0, 5, time.UTC)
	for _, c := range []crossing{
		{nil, nil},
		{"alice", "alice"},
		{[]byte("png"), []byte("png")},
		{true, true},
		{int64(7), int64(7)},
		{7, int64(7)},
		{int32(7), int64(7)},
		{2.5, 2.5},
		{float32(2.5), 2.5},
		{at, at.Format(time.RFC3339Nano)},
		{named{"bob"}, "{bob}"},
	} {
		require.Equal(t, c.want, dbclient.Cell(dbclient.ValueOf(c.in)), "%#v", c.in)
	}
	require.Nil(t, dbclient.Cell(&databasev1.SQLValue{}))
}

func TestARefusalIsReadBackAsTheArmItNames(t *testing.T) {
	refusal := func(arm string) error {
		e := connect.NewError(connect.CodeInvalidArgument, errors.New("refused"))
		if arm != "" {
			e.Meta().Set(dbclient.ArmHeader, arm)
		}
		return e
	}
	require.ErrorIs(t, dbclient.ModelError(refusal(dbclient.ArmMiss)), wasmtier.ErrNotFound)
	require.ErrorIs(t, dbclient.ModelError(refusal(dbclient.ArmStatement)), wasmtier.ErrStatementFailed)
	require.ErrorIs(t, dbclient.ModelError(refusal(dbclient.ArmMalformed)), wasmtier.ErrMalformed)
	require.ErrorIs(t, dbclient.ModelError(refusal(dbclient.ArmWidth)), wasmtier.ErrWrongWidth)

	unnamed := refusal("")
	require.Equal(t, unnamed, dbclient.ModelError(unnamed))
	plain := errors.New("plain")
	require.Equal(t, plain, dbclient.ModelError(plain))
	require.NoError(t, dbclient.ModelError(nil))

	require.NoError(t, dbclient.TierError(nil))
	require.ErrorIs(t, dbclient.TierError(connect.NewError(connect.CodeNotFound, plain)), wasmtier.ErrNotFound)
	require.Equal(t, plain, dbclient.TierError(plain))
}
