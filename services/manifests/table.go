package manifests

import (
	"context"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
)

// Table is manifests as the build service reads and writes it: the publish a
// deploy makes with the reads it makes around it.
type Table interface {
	Publish(ctx context.Context, p Publication) (ObjectID, error)
	Environments(ctx context.Context, project string) ([]string, error)
	Resolve(ctx context.Context, project, environment string) (Pointer, error)
	Object(ctx context.Context, id ObjectID) ([]byte, error)
	Manifest(ctx context.Context, project, environment string) (Manifest, ObjectID, error)
}

var (
	_ Table = (*State)(nil)
	_ Table = (*Client)(nil)
)

// DialTable is a client of manifests at id, as its table.
func DialTable(h host.Host, id libp2ppeer.ID) (Table, error) { return NewClient(h, id) }

// TableOn is manifests' table as services on h reach it: the store of manifests
// beside them, else a client of one discovery names.
func TableOn(h service.Host) *rpc.Reacher[Table] {
	return service.ReachAs(h, Protocol, func(s Service) Table { return s.Local() }, DialTable)
}
