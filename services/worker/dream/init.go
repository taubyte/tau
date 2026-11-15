// Package dream runs the worker on a peer of an in-process mesh. It proves the
// lookup over real streams and a real manifests. It cannot prove the tier without a
// container backend: the pool is built from the runtimes Start is given, and a
// cloud supplying none stops at the tier (proven in pkg/invoke/container).
package dream

import (
	"context"
	"io"
	"sync"

	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/mesh"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/worker/engine"
)

// Start runs a worker on a new peer of m, on the tiers given, reading projects
// from manifests on the peer named, and answers the peer. The worker is closed
// with the mesh, before its peer.
func Start(m *mesh.Mesh, registerAt libp2ppeer.ID, tiers ...invoke.Runtime) (peer.Node, error) {
	return m.Add(func(node peer.Node) error {
		svc, err := create(m.Context(), node.Host(), registerAt, tiers)
		if err != nil {
			return err
		}
		m.OnClose(svc)
		return nil
	})
}

func create(ctx context.Context, h host.Host, at libp2ppeer.ID, tiers []invoke.Runtime) (io.Closer, error) {
	// pkg/invoke refuses a pool with no tiers, so a cloud that supplied none gets a
	// single tier that starts nothing and says so.
	if len(tiers) == 0 {
		tiers = []invoke.Runtime{absent{}}
	}

	pool, err := invoke.NewPool(invoke.WithRuntime(tiers...))
	if err != nil {
		return nil, err
	}

	svc, err := engine.New(h, engine.Config{},
		engine.WithManifests(&cloudManifests{host: h, at: at}),
		engine.WithPool(pool))
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := svc.Start(ctx); err != nil {
		svc.Close()
		pool.Close()
		return nil, err
	}
	return closer{svc: svc, pool: pool}, nil
}

type closer struct {
	svc  *engine.Service
	pool *invoke.Pool
}

// Close stops the worker, then the pool: worker.Service never closes its pool, and
// this pool was built here.
func (c closer) Close() error {
	err := c.svc.Close()
	c.pool.Close()
	return err
}

// cloudManifests reads from manifests on one named peer, dialling on first use
// so a worker can be up before its manifests answers.
type cloudManifests struct {
	host host.Host
	at   libp2ppeer.ID

	mu     sync.Mutex
	client *manifests.Client
}

func (r *cloudManifests) Resolve(ctx context.Context, project, environment string) (manifests.Pointer, error) {
	c, err := r.dial()
	if err != nil {
		return manifests.Pointer{}, err
	}
	return c.Resolve(ctx, project, environment)
}

func (r *cloudManifests) Object(ctx context.Context, id manifests.ObjectID) ([]byte, error) {
	c, err := r.dial()
	if err != nil {
		return nil, err
	}
	return c.Object(ctx, id)
}

func (r *cloudManifests) dial() (*manifests.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		return r.client, nil
	}

	c, err := manifests.NewClient(r.host, r.at)
	if err != nil {
		return nil, err
	}
	r.client = c
	return c, nil
}

// absent exists only so a pool can be built. Its name matches no tier in the
// vocabulary, so the pool answers ErrNoRuntime naming the tier the config asked for.
type absent struct{}

func (absent) Name() string { return "none" }

func (absent) Start(context.Context, invoke.Spec) (invoke.Instance, error) {
	return nil, invoke.ErrNoRuntime
}
