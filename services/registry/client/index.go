package client

import (
	"context"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// Index is the registry's index as a reader caches it: the artifact each identity
// names, kept until the registry node it was read from says it changed, or the session
// it was bound to ends (pkg/protocolcache). An identity no node has heard of is asked
// again each time.
type Index struct {
	w        *protocolcache.Watcher[*Remote]
	resolved *protocolcache.Cache[*Remote, resolveRead, Artifact]
	retry    rpc.Retry
}

// Index is the registry's index as a reader on c's node caches it.
func (c *Client) Index() *Index {
	w := protocolcache.NewWatcher(indexed{c.node}, protocolcache.DefaultWatcherLimits)
	return &Index{
		w: w, retry: rpc.RetryOf(c.node),
		resolved: protocolcache.NewCache[*Remote, resolveRead, Artifact](w, protocolcache.DefaultCacheLimits, nil),
	}
}

// Resolve is the artifact id names; ErrNotFound for one never kept.
func (x *Index) Resolve(ctx context.Context, id Identity) (Artifact, error) {
	if err := id.Valid(); err != nil {
		return Artifact{}, err
	}
	return rpc.Read(ctx, x.retry, rpc.Reads{}, x.resolved, resolveRead{id: id})
}

// Held is how many artifacts the index keeps.
func (x *Index) Held() int { return x.resolved.Len() }

// Live is how many registry nodes the index holds a live session on.
func (x *Index) Live() int { return x.w.Live() }

// Close ends every session and forgets every answer.
func (x *Index) Close() error {
	x.w.Close()
	return nil
}

// indexed is where a reader finds the registry nodes it caches the index through.
type indexed struct{ node taupeer.Node }

func (i indexed) Found() ([]libp2ppeer.ID, error) { return service.Found(i.node, Protocol) }

func (i indexed) Dial(id libp2ppeer.ID) (*Remote, error) { return dial(i.node.Host(), id) }

func (i indexed) Retry() rpc.Retry { return rpc.RetryOf(i.node) }

// resolveRead is one identity's artifact, as a reader caches it.
type resolveRead struct{ id Identity }

func (r resolveRead) From(ctx context.Context, n *Remote, b protocolcache.Bind) (Artifact, bool, error) {
	req := connect.NewRequest(&registryv1.ResolveRequest{Identity: WireIdentity(r.id)})
	b.On(req.Header())
	res, err := n.svc.Resolve(ctx, req)
	if err != nil {
		return Artifact{}, protocolcache.WasBound(nil, err), Unwire(err)
	}
	a, err := ArtifactOf(res.Msg)
	return a, protocolcache.WasBound(res.Header(), nil), err
}

// Watch opens a reader's session on this registry node.
func (r *Remote) Watch(ctx context.Context) (protocolcache.Stream, error) {
	return r.svc.Watch(ctx, connect.NewRequest(&protocolcachev1.WatchRequest{}))
}

// Forget releases entries this reader no longer caches on session.
func (r *Remote) Forget(ctx context.Context, session string, entries []uint64) error {
	_, err := r.svc.Forget(ctx, connect.NewRequest(&protocolcachev1.ForgetRequest{Session: session, Entries: entries}))
	return err
}
