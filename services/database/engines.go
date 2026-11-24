package database

import (
	"context"
	gosql "database/sql"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/pkg/database"
	docengine "github.com/taubyte/tau/pkg/database/engines/document"
	kvengine "github.com/taubyte/tau/pkg/database/engines/kv"
	sqlengine "github.com/taubyte/tau/pkg/database/engines/sql"
	"github.com/taubyte/tau/pkg/database/engines/sql/distributed"
	"github.com/taubyte/tau/pkg/database/engines/sql/distributed/swarm"
	vecengine "github.com/taubyte/tau/pkg/database/engines/vector"
)

// ErrNoDriver is an external engine the section names over a driver this binary
// does not link.
var ErrNoDriver = errors.New("database: no such database driver is linked into this binary")

// Database is one external engine, by the vocabulary's name, and the database/sql
// driver it connects with.
type Database struct {
	Engine string `yaml:"engine"`
	Driver string `yaml:"driver"`
}

// DefaultDatabases is every external engine the vocabulary names over its usual
// driver: postgres over pgx (the name jackc/pgx/v5/stdlib registers) and mysql over
// go-sql-driver's.
func DefaultDatabases() []Database {
	return []Database{{Engine: "postgres", Driver: "pgx"}, {Engine: "mysql", Driver: "mysql"}}
}

// external makes each engine the vocabulary names over the driver it connects with.
var external = map[string]func(driver string) database.Engine{
	"postgres": func(driver string) database.Engine { return sqlengine.Postgres(driver) },
	"mysql":    func(driver string) database.Engine { return sqlengine.MySQL(driver) },
}

// registerExternal adds the external engines wanted, each over its driver. One the
// section names over a driver this binary does not link is refused; a default one is
// left out, since registering an engine opens its driver.
func registerExternal(ctx context.Context, registry *database.Registry, wanted []Database) error {
	named := true
	if len(wanted) == 0 {
		wanted, named = DefaultDatabases(), false
	}
	linked := gosql.Drivers()
	for _, db := range wanted {
		make, ok := external[db.Engine]
		if !ok {
			return fmt.Errorf("database: %q is not an external database engine; the engines are postgres and mysql", db.Engine)
		}
		if !slices.Contains(linked, db.Driver) {
			if named {
				return fmt.Errorf("%w: %s for %s", ErrNoDriver, db.Driver, db.Engine)
			}
			continue
		}
		if err := registry.Register(ctx, make(db.Driver)); err != nil {
			return fmt.Errorf("database: registering the %s engine: %w", db.Engine, err)
		}
	}
	return nil
}

// registerOwn adds tau's own kv, document and vector engines over the replicated
// stores.
func registerOwn(ctx context.Context, registry *database.Registry, stores database.Stores) error {
	kv, err := kvengine.New(stores)
	if err != nil {
		return err
	}
	docs, err := docengine.New(stores)
	if err != nil {
		return err
	}
	vectors, err := vecengine.New(stores)
	if err != nil {
		return err
	}
	for _, engine := range []database.Engine{kv, docs, vectors} {
		if err := registry.Register(ctx, engine); err != nil {
			return fmt.Errorf("database: %w", err)
		}
	}
	return nil
}

// registerSQL adds tau's own sql: a musql database per declared database under root,
// its copies meeting over the host and pubsub. A node with no root, host or pubsub
// registers none, and a sql database then answers "no engine" by name: one kept in a
// temporary directory loses every row with the process, and one with no router
// reaches no copy but its own.
func registerSQL(ctx context.Context, registry *database.Registry, root string, h host.Host, bus swarm.PubSub) (io.Closer, error) {
	if root == "" || h == nil || bus == nil {
		return nil, nil
	}
	mesh, err := swarm.New(ctx, h, bus)
	if err != nil {
		return nil, fmt.Errorf("database: sql: %w", err)
	}
	engine, err := distributed.New(sqlNode{distributed.UnderRoot(root), mesh})
	if err == nil {
		err = registry.Register(ctx, engine)
	}
	if err != nil {
		mesh.Close()
		return nil, fmt.Errorf("database: sql: %w", err)
	}
	return mesh, nil
}

// sqlNode keeps a sql database under this node's root, its copies meeting through
// the mesh.
type sqlNode struct {
	distributed.UnderRoot
	*swarm.Mesh
}
