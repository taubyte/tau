package database

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"
)

// declaring builds a declarations over one compiled project of database, declared
// at path, so a test can ask what a database IS without standing up a service to
// ask through.
// declaring is the declarations of a project holding database at path, with the
// documents beside it, by path.
func declaring(t *testing.T, path, database string, beside ...string) *declarations {
	t.Helper()
	docs := map[string]string{"/project.yaml": projectYAML, path: database}
	for i := 0; i+1 < len(beside); i += 2 {
		docs[beside[i]] = beside[i+1]
	}
	raw := compiledFrom(t, docs)
	projects, err := manifests.NewCache(&published{revision: 1, object: raw}, specs.Load)
	require.NoError(t, err)
	return &declarations{projects: projects}
}

func sessions(t *testing.T, d *declarations) declared {
	t.Helper()
	got, err := d.of(context.Background(), address{project: projectID, environment: "prod", id: kvID})
	require.NoError(t, err)
	return got
}

func TestPerModelDeclarationsTravelAsOptions(t *testing.T) {
	d := declaring(t, "/database/knowledge.yaml",
		"id: "+vectorID+"\nvector:\n    dimensions: 1536\n    metric: cosine\n    distributed:\n        consensus: crdt\n        size: 64MB\n")

	// Reading a declaration is not agreeing to serve it.
	got, err := d.of(context.Background(),
		address{project: projectID, environment: "prod", id: vectorID})
	require.NoError(t, err)

	require.Equal(t, "1536", got.spec.Options["dimensions"])
	require.Equal(t, "cosine", got.spec.Options["metric"])

	// And this cloud serves it.
	require.NoError(t, got.serves(servedConsensus))
}

func TestAConnectorWritesNoConsensusAndGetsTheDefault(t *testing.T) {
	d := declaring(t, "/database/sessions.yaml", "id: "+kvID+"\nsql:\n    postgres:\n        host: db.example.com:5432\n        database: sessions\n"+
		"        credentials:\n            name: dbpass\n", "/secret/dbpass.yaml", "id: 5a8d6c43-3b0e-4a34-9d2f-0c6f1e7b9a21\nrotation: 720h\n")

	require.Equal(t, defaultConsensus, sessions(t, d).spec.Consensus)
	require.Equal(t, defaultConsensus, sessions(t, d).wants())
	require.Equal(t, database.Raft, declared{spec: database.Spec{Consensus: database.Raft}}.wants())
}

func TestAConsensusThisNodeWasNotGivenIsRefusedByName(t *testing.T) {
	d := declaring(t, "/database/sessions.yaml", "id: "+kvID+"\nkv:\n    distributed:\n        consensus: raft\n        size: 64MB\n")

	ledger := sessions(t, d)
	require.ErrorIs(t, ledger.serves(servedConsensus), ErrConsensusUnserved)
	require.ErrorContains(t, ledger.serves(servedConsensus), "raft")
	require.NoError(t, ledger.serves([]string{database.CRDT, database.Raft}))
}

func TestEveryModelsConnectionIsReadOffItsOwnBlock(t *testing.T) {
	size := int64(42)
	sql := blockOf(specs.Database{Type: specs.DatabaseTypeSql, Sql: specs.DatabaseSql{
		Engine: specs.DatabaseSqlEnginePostgres, Host: "db:5432", Database: "shop",
		Consensus: specs.DatabaseSqlConsensusRaft, Tls: specs.DatabaseSqlTlsDisable, Size: &size,
		CredentialsName: "dbpass",
	}})
	require.Equal(t, typeBlock{specs.DatabaseSqlEnginePostgres, "db:5432", "shop", specs.DatabaseSqlConsensusRaft, "dbpass", &size, true}, sql)

	document := blockOf(specs.Database{Type: specs.DatabaseTypeDocument, Document: specs.DatabaseDocument{
		Engine: specs.DatabaseDocumentEngineMongo, Host: "mongo", Database: "docs", Tls: specs.DatabaseDocumentTlsRequire,
	}})
	require.Equal(t, "mongo", document.host)
	require.False(t, document.plaintext, "require is not disable")

	kv := blockOf(specs.Database{Type: specs.DatabaseTypeKv, Kv: specs.DatabaseKv{Engine: specs.DatabaseKvEngineDistributed, Size: &size}})
	require.Equal(t, typeBlock{engine: specs.DatabaseKvEngineDistributed, size: &size}, kv)

	vector := blockOf(specs.Database{Type: specs.DatabaseTypeVector, Vector: specs.DatabaseVector{Consensus: specs.DatabaseVectorConsensusCrdt}})
	require.Equal(t, specs.DatabaseVectorConsensusCrdt, vector.consensus)

	require.Equal(t, typeBlock{}, blockOf(specs.Database{}))
}

// published is a register holding one deployment, for the declarations a test reads
// through it.
type published struct {
	revision uint64
	object   []byte
}

func (p *published) Resolve(context.Context, string, string) (manifests.Pointer, error) {
	return manifests.Pointer{Object: manifests.IDOf(p.object), Revision: p.revision}, nil
}

func (p *published) Object(_ context.Context, id manifests.ObjectID) ([]byte, error) {
	if id == manifests.IDOf(p.object) {
		return p.object, nil
	}
	return nil, fmt.Errorf("no such object")
}
