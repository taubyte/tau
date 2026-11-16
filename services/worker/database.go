package worker

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	databaseService "github.com/taubyte/tau/services/database"
	nodeDatabase "github.com/taubyte/tau/services/worker/database"
)

// The database adapters are services/worker/database's; the worker reaches its node's databases, names
// stores, registers closers, and hands over raft, the vault and the composer's
// registry. A node running the database service serves kv from it; one without falls
// back to these engines (see kvBacking).

// databaseBacking is one consumer's databases: connections, their stores, and the
// groups ledgers are ordered in. One per consumer, so the wasm tier's fallback and the
// database service keep separate store tables; nothing crosses today since the
// adapter refuses a ledger before asking for a store.
type databaseBacking struct {
	*nodeDatabase.Databases

	holdings *databaseService.Copies
	ledgers  *databaseService.RaftLedgers
}

// newDatabases wires one backing over what this node was given.
//
// THE GROUP TABLE IS BUILT HERE AND NOT ON FIRST USE, because building it costs
// nothing — it opens no group, which is the promise the ledger keeps — and
// because a table built lazily would have to be built again after Close, on a
// node whose groups are gone.
func newDatabases(n *Service) (*databaseBacking, error) {
	b := &databaseBacking{}

	ledgers, err := databaseService.NewRaftLedgers(n.groups, databaseService.LedgerBudget)
	if err != nil {
		return nil, fmt.Errorf("worker: %s: %w", databaseService.Descriptor.Name, err)
	}
	b.ledgers = ledgers

	holdings, err := databaseService.NewCopies(
		databaseStores{node: n},
		b.ledgers,
		// Holding is a fact about this node's bytes, so it is its own set that
		// answers it.
		n.disk,
	)
	if err != nil {
		return nil, fmt.Errorf("worker: %s: %w", databaseService.Descriptor.Name, err)
	}
	b.holdings = holdings

	// THE COMPOSER'S REGISTRY AS IT IS, nil included: nothing here links a
	// database driver, and which engines a deployment has is the node composer's
	// to say. tau's own three are registered by the adapter on first use.
	databases, err := nodeDatabase.New(n.engines, holdings.Entries, vaultSecrets{node: n})
	if err != nil {
		return nil, fmt.Errorf("worker: %s: %w", databaseService.Descriptor.Name, err)
	}
	b.Databases = databases
	return b, nil
}

// Close releases the connections and then the groups this backing opened.
//
// IN THAT ORDER, because a ledger's connection is a prefix over a group: closing
// the group first would leave the kv connection above it writing into a store
// whose cluster is gone.
func (b *databaseBacking) Close() error {
	err := b.Databases.Close()
	if b.ledgers != nil {
		err = errors.Join(err, b.ledgers.Close())
	}
	return err
}

// vaultSecrets reads the secret a connection's credentials were declared as, through
// the worker's vault, read when asked since the backings are built before it is.
type vaultSecrets struct{ node *Service }

var _ nodeDatabase.Secrets = vaultSecrets{}

func (s vaultSecrets) Secret(ctx context.Context, project, environment, name string) (string, error) {
	return s.node.vault.Secret(ctx, project, environment, name)
}

// databaseStores opens the store one database's entries live in, on the first
// request that reaches that database — the same lazy seam cache.go and volume.go
// keep, with the name as its argument because
// a node carries one store per database rather than one for all of them.
type databaseStores struct{ node *Service }

var _ databaseService.Stores = databaseStores{}

func (s databaseStores) Store(name string) (database.Store, error) {
	db, err := s.node.shared(name)
	if err != nil {
		return nil, fmt.Errorf("worker: opening the store for %s: %w", name, err)
	}
	// THROUGH addCloser AND NOT AN APPEND, because this runs on the request
	// path: two concurrent first-opens of different backings would otherwise
	// append to one slice at once.
	s.node.addCloser(closerFunc(db.Close))
	return pkgcache.Over(db), nil
}

// Release lets go of this node's copy.
//
// IT IS OPENED TO BE DESTROYED AND NOT REGISTERED WITH THE CLOSERS. Not open is
// not absent — a restarted node holds bytes it has never opened — and the
// factory caches by path, so this is the store the node was serving from when
// there was one. Destroying closes it and drops it from the factory, so a later
// open builds a new one from whatever the fleet still holds.
func (s databaseStores) Release(ctx context.Context, name string) error {
	db, err := s.node.shared(name)
	if err != nil {
		return err
	}

	destroyer, ok := db.(interface {
		Destroy(context.Context) error
	})
	if !ok {
		return fmt.Errorf("worker: this store cannot release a database it holds")
	}
	return destroyer.Destroy(ctx)
}

// ErrDatabaseStarting is a kv opened on a node whose database service has started
// and does not listen yet, which it does once the region's settings are heard.
var ErrDatabaseStarting = connect.NewError(connect.CodeUnavailable, errors.New("worker: this node's database service does not listen yet"))

// kvBacking is what the wasm tier opens a kv through: the database service on this
// node when it runs one (Local(), no hop), otherwise this node's own engines. Which
// is asked at each open: the database service listens once the region's settings
// are heard, which may be after the worker starts. Reaching a remote database
// service is not wired yet.
func (n *Service) kvBacking(own wasmtier.KVs) wasmtier.KVs {
	return besideKVs{host: n.host, own: own}
}

// besideKVs is the kv a workload opens on this node.
type besideKVs struct {
	host service.Host
	own  wasmtier.KVs
}

func (b besideKVs) OpenKV(ctx context.Context, grant invoke.Grant) (wasmtier.KV, error) {
	if d, ok := service.Local[databaseService.Service](b.host, databaseService.Protocol); ok {
		return d.Local().OpenKV(ctx, grant)
	}
	// A database service that has started and does not listen yet is waited for, not
	// stood in for: these engines' copy would be a second store for the same kv.
	for _, r := range b.host.Running() {
		if r.Name == databaseService.Descriptor.Name {
			return nil, ErrDatabaseStarting
		}
	}
	return b.own.OpenKV(ctx, grant)
}
