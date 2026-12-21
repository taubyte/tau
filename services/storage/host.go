package storage

import (
	"context"
	"fmt"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/namespace"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	cm "github.com/taubyte/tau/services/cm/client"
)

// closer is a close that answers nothing, as a database's does.
type closer func()

func (c closer) Close() error { c(); return nil }

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// Start runs this service on its node: its bytes in the peer's blockstore, its
// node-local rows under the peer's datastore, its shards and catalog as replicated
// databases on the peer, the other storage nodes whoever discovery finds serving
// storage, R and K from cm.
func (s *server) Start(ctx context.Context) error {
	h, cfg, p := s.h, s.section, s.h.Peer()

	logger := logging.Logger("tau.storage")

	// A NODE DOES NOT SERVE BEFORE IT HAS WHAT IT NEEDS: the region's settings from
	// cm, wherever cm runs and whenever it starts, without which it would not know how
	// many copies to place or wait for. It listens once it has them, so discovery
	// names it only then.
	waiting, stop := context.WithCancel(ctx)
	region := cm.New(h.Peer()).Settings()
	s.also = append(s.also, closer(stop), region)
	s.region = region

	// EVERY DATABASE HERE IS UNDER THIS SERVICE'S NAME, so nothing else on the
	// peer opens one.
	open := func(name string) (kvdb.Instance, error) {
		return pkgkvdb.Open(p, Descriptor.Name+"/"+name, pkgkvdb.WithLogger(logger))
	}
	db, err := open("catalog")
	if err != nil {
		return fmt.Errorf("storage: opening the catalog: %w", err)
	}
	s.also = append(s.also, closer(db.Close))

	err = s.assemble(p, cfg,
		withBytes(peerBytes{Node: p}),
		withLocal(namespace.Wrap(p.Store(), ds.NewKey("storage/local"))),
		withShards(newDatabaseShards(open)),
		withCatalog(newCatalog(db)),
		withLogger(logger.Errorf),
	)
	if err != nil {
		return err
	}
	go func() {
		if _, err := region.Wait(waiting); err != nil {
			return
		}
		if err := s.serve(ctx); err != nil {
			if !s.closed.Load() {
				logger.Errorf("listening: %v", err)
			}
			return
		}
		h.Serve(Protocol, s)
	}()
	return nil
}
