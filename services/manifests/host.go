package manifests

import (
	"context"
	"time"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/protocolcache"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/manifests/client"
)

var logger = logging.Logger("tau.manifests")

// retentionPoll is how often manifests' database rereads the region's retention.
const retentionPoll = time.Minute

func (s *server) Descriptor() service.Descriptor { return client.Descriptor }

// Start runs manifests on its node: its rows in a replicated database on the peer,
// which follows the retention the region's settings give.
func (s *server) Start(ctx context.Context) error {
	h := s.h
	region := cm.New(h.Peer()).Settings()
	s.region = region
	// The watches hear every change the database commits, merged from another
	// manifests node as much as written here, so a reader is told either way.
	s.watches = protocolcache.NewServer(protocolcache.DefaultLimits, client.Answers{})
	db, err := pkgkvdb.Open(h.Peer(), client.Descriptor.Name,
		pkgkvdb.WithLogger(logger),
		pkgkvdb.WithObserver(s.watches),
		pkgkvdb.WithRetentionFrom(cm.Retention{Source: region, Service: client.Descriptor.Name}, retentionPoll))
	if err != nil {
		return err
	}
	s.db = db
	store, err := NewKVStore(db)
	if err != nil {
		return err
	}
	if err := s.assemble(h.Peer().Host(), withStore(store), withKept(regionKept{region})); err != nil {
		return err
	}
	if err := s.serve(ctx); err != nil {
		return err
	}
	h.Serve(client.Protocol, s)
	return nil
}

// regionKept is the region's count of revisions to keep, as far as it is known: a
// prune is redone by the next publish, so it never waits for cm.
type regionKept struct{ region *cm.Settings }

func (k regionKept) Kept(ctx context.Context) (int, error) {
	r, err := k.region.Known(ctx)
	if err != nil {
		return 0, err
	}
	return r.Revisions, nil
}
