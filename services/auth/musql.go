package auth

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/auth/orgs"
	"github.com/taubyte/tau/services/auth/txn"
)

// Database is auth's one musql database (D86, D95): its raft group's namespace, and
// the name its copies sync under. Users and orgs are tables of their own in it.
const Database = "auth"

// authDB is auth's own musql database on a raft group of auth's nodes (D87, D91,
// D93), its tables made by the first write.
type authDB struct {
	*raftsql.Database
	tables *txn.DB
	// group is who writes: the database's group.
	group raft.Cluster
}

// openDB opens auth's database under root, its group on groups.
func openDB(ctx context.Context, root string, groups raft.Groups, h host.Host, peers service.Finder) (*authDB, error) {
	if root == "" {
		return nil, errors.New("auth: its node has no root to keep its database in")
	}
	db, err := raftsql.Open(ctx, raftsql.Config{Root: root, Name: Database, Protocol: Protocol, Groups: groups, Host: h, Peers: peers})
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	tables, err := txn.New(db.SQL(), "users", slices.Concat(accountsSchema, gitTokenSchema, orgs.Schema, orgs.LinkSchema)...)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("auth: reading its database: %w", err), db.Close())
	}
	return &authDB{Database: db, tables: tables, group: db.Group()}, nil
}
