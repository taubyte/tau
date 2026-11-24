package database

import (
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/database"
	databasev1 "github.com/taubyte/tau/pkg/proto/gen/tau/database/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/database/v1/databasev1connect"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
)

// Drives the service over a real libp2p stream: what a caller can reach and what it
// is refused.

const (
	projectID  = "09b83a85-a957-8020-b4be-3f4bc085572b"
	kvID       = "8746407d-ca47-8679-b1b1-2b8ac435f075"
	sqlID      = "b16cf21e-9ede-8f18-83fd-0e7d33b752ce"
	raftID     = "60354a1e-0093-8d8d-89af-7fff31ea3a67"
	vectorID   = "50efdf6c-3169-846b-9843-e6baa5206070"
	documentID = "7d0c4f9e-2b1a-4c3d-8e5f-6a7b8c9d0e1f"
)

// compiled is a project with four databases: one this service serves, one of a
// model it does not, and one asking for a consensus it does not keep.
func compiled() []byte {
	doc := map[string]any{
		"object": map[string]any{
			"id":   projectID,
			"name": "shop",
			"database": map[string]any{
				kvID: map[string]any{
					"name": "sessions", "type": "kv",
					"kv": map[string]any{"engine": "distributed", "consensus": "crdt", "size": float64(64 << 20)},
				},
				sqlID: map[string]any{
					"name": "orders", "type": "sql",
					"sql": map[string]any{"engine": "postgres", "host": "db.example.com:5432", "database": "orders", "credentials": map[string]any{"name": "dbpass"}},
				},
				raftID: map[string]any{
					"name": "ledger", "type": "kv",
					"kv": map[string]any{"engine": "distributed", "consensus": "raft", "size": float64(1 << 20)},
				},
				documentID: map[string]any{
					"name": "profiles", "type": "document",
					"document": map[string]any{"engine": "distributed", "consensus": "crdt"},
				},
				vectorID: map[string]any{
					"name": "knowledge", "type": "vector",
					"vector": map[string]any{
						"engine": "distributed", "consensus": "crdt",
						"dimensions": float64(1536), "metric": "cosine",
					},
				},
			},
		},

		// The index makes an id addressable (pkg/specs reads it backwards).
		"indexes": map[string]any{
			"projects/" + projectID + "/database/sessions/links": []any{
				"branches/main/projects/" + projectID + "/database/" + kvID},
			"projects/" + projectID + "/database/orders/links": []any{
				"branches/main/projects/" + projectID + "/database/" + sqlID},
			"projects/" + projectID + "/database/ledger/links": []any{
				"branches/main/projects/" + projectID + "/database/" + raftID},
			"projects/" + projectID + "/database/profiles/links": []any{
				"branches/main/projects/" + projectID + "/database/" + documentID},
			"projects/" + projectID + "/database/knowledge/links": []any{
				"branches/main/projects/" + projectID + "/database/" + vectorID},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return raw
}

// floorOf is cm answering a region whose databases are each held by replication
// nodes.
func floorOf(replication int) *cmmock.CM {
	region := settings.Defaults()
	region.Replication = replication
	return cmmock.New(region)
}

// serving is the service on one host and a client on another, over mocknet.
func serving(t *testing.T) (databasev1connect.DatabaseServiceClient, *server) {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)

	engine := &accounting{}
	registry := database.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), engine))

	s, _ := serveOn(t, mn, reg, settings.Defaults().Replication,
		withEngines(registry),
		withIdle(time.Hour))

	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	conn, err := rpc.NewClient(caller.Host(), s.host.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	return databasev1connect.NewDatabaseServiceClient(conn.HTTP(), conn.URL()), s
}

func ref(id string) *databasev1.Ref {
	return &databasev1.Ref{Project: projectID, Environment: "prod", Id: id}
}

func TestADatabaseRoundTripsOverTheWire(t *testing.T) {
	client, s := serving(t)

	_, err := client.KVPut(t.Context(), connect.NewRequest(&databasev1.KVPutRequest{
		Ref: ref(kvID), Key: "token-1", Value: []byte("alice"),
	}))
	require.NoError(t, err)

	got, err := client.KVGet(t.Context(), connect.NewRequest(&databasev1.KVGetRequest{
		Ref: ref(kvID), Key: "token-1",
	}))
	require.NoError(t, err)
	require.Equal(t, "alice", string(got.Msg.GetValue()))

	require.Equal(t, 1, s.Held(), "the database is warm after the call that opened it")

	// A KEY NOBODY WROTE IS NotFound, not an empty value.
	_, err = client.KVGet(t.Context(), connect.NewRequest(&databasev1.KVGetRequest{
		Ref: ref(kvID), Key: "never-written",
	}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	// AND DELETING WHAT IS NOT THERE SUCCEEDS: the caller wanted it gone.
	_, err = client.KVDelete(t.Context(), connect.NewRequest(&databasev1.KVDeleteRequest{
		Ref: ref(kvID), Key: "never-written",
	}))
	require.NoError(t, err)
}

func TestAnotherModelReachedThroughKVIsTheCallersMistake(t *testing.T) {
	client, _ := serving(t)

	_, err := client.KVGet(t.Context(), connect.NewRequest(&databasev1.KVGetRequest{
		Ref: ref(sqlID), Key: "anything",
	}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err),
		"a sql database reached through a kv call is the caller's mistake, not an outage")
	require.ErrorContains(t, err, "is a sql")
}

func TestANodeThatCannotKeepAConsensusRefusesByName(t *testing.T) {
	client, _ := serving(t)

	_, err := client.KVPut(t.Context(), connect.NewRequest(&databasev1.KVPutRequest{
		Ref: ref(raftID), Key: "entry", Value: []byte("1"),
	}))
	require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	require.ErrorContains(t, err, "does not keep that consensus")
	require.ErrorContains(t, err, "raft", "the refusal names what was asked for")
}

func TestAnIdThisDeploymentDoesNotDeclareIsNotFound(t *testing.T) {
	client, _ := serving(t)

	_, err := client.KVGet(t.Context(), connect.NewRequest(&databasev1.KVGetRequest{
		Ref: ref("QmNobodyDeclaredThis"), Key: "k",
	}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

func TestAnAddressWithAHoleInItSaysWhichPart(t *testing.T) {
	client, _ := serving(t)

	type testCase struct {
		name string
		ref  *databasev1.Ref
		says string
	}
	for _, tc := range []testCase{
		{"no project", &databasev1.Ref{Environment: "prod", Id: kvID}, "no project"},
		{"no environment", &databasev1.Ref{Project: "shop", Id: kvID}, "no environment"},
		{"no id", &databasev1.Ref{Project: "shop", Environment: "prod"}, "no database id"},
		{"a separator", &databasev1.Ref{Project: "shop", Environment: "prod", Id: "a/b"}, "carries a separator"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := client.KVGet(t.Context(), connect.NewRequest(&databasev1.KVGetRequest{
				Ref: tc.ref, Key: "k",
			}))
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
			require.ErrorContains(t, err, tc.says)
		})
	}
}

func TestListPagesByKey(t *testing.T) {
	client, _ := serving(t)

	for _, key := range []string{"a", "b", "c", "d"} {
		_, err := client.KVPut(t.Context(), connect.NewRequest(&databasev1.KVPutRequest{
			Ref: ref(kvID), Key: key, Value: []byte(key),
		}))
		require.NoError(t, err)
	}

	first, err := client.KVList(t.Context(), connect.NewRequest(&databasev1.KVListRequest{
		Ref: ref(kvID), Limit: 2,
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b"}, first.Msg.GetKeys())
	require.True(t, first.Msg.GetMore())

	next, err := client.KVList(t.Context(), connect.NewRequest(&databasev1.KVListRequest{
		Ref: ref(kvID), Limit: 2, After: "b",
	}))
	require.NoError(t, err)
	require.Equal(t, []string{"c", "d"}, next.Msg.GetKeys())
	require.False(t, next.Msg.GetMore())
}
