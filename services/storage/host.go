package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/namespace"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	cm "github.com/taubyte/tau/services/cm/client"
)

// remembered is how long a put's id is kept: as long as its caller may ask again,
// which is its node's retry bound, read as this node's and never under the default.
func remembered(n taupeer.Node) time.Duration {
	return max(rpc.RetryOf(n).Defaults().For, rpc.DefaultRetryFor)
}

// closer is a close that answers nothing, as a database's does.
type closer func()

func (c closer) Close() error { c(); return nil }

func (s *server) Descriptor() service.Descriptor { return Descriptor }

// build is a server on n, finding the other storage nodes by its discovery, not yet
// serving.
func build(n taupeer.Node, cfg Config, opts ...option) (*server, error) {
	if n == nil {
		return nil, errors.New("storage: no node")
	}
	s := &server{}
	if err := s.assemble(n.Host(), n, discovery.Find(n, Protocol), cfg, opts...); err != nil {
		return nil, err
	}
	s.puts.For = remembered(n)
	return s, nil
}

// Start runs this service on its node: its bytes in its own DAG, its node-local rows
// in its own datastore, its shards and catalog as replicated databases over them, the
// other storage nodes whoever discovery finds serving storage, R and K from cm.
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

	bytes, err := bytesOf(p)
	if err != nil {
		return err
	}
	err = s.assemble(p.Host(), p, discovery.Find(p, Protocol), cfg,
		withBytes(bytes),
		withLocal(namespace.Wrap(p.Store(), ds.NewKey("storage/local"))),
		withShards(newDatabaseShards(open)),
		withCatalog(newCatalog(db)),
		withLogger(logger.Errorf),
	)
	if err != nil {
		return err
	}
	s.puts.For = remembered(p)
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
