package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"connectrpc.com/connect"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1/cachev1connect"
)

// Copies are the replicated caches one service holds on a node. It answers the
// service's other nodes asking for a copy (CacheSyncService), and hands each
// write they publish to its cache.
type Copies struct {
	mu     sync.RWMutex
	caches map[string]*Replicated
}

var _ cachev1connect.CacheSyncServiceHandler = (*Copies)(nil)

func NewCopies() *Copies { return &Copies{caches: map[string]*Replicated{}} }

// Hold adds c to what this node answers for.
func (cs *Copies) Hold(c *Replicated) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.caches[c.name] = c
}

// Release stops answering for the cache named name.
func (cs *Copies) Release(name string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.caches, name)
}

func (cs *Copies) held(name string) (*Replicated, bool) {
	cs.mu.RLock()
	defer cs.mu.RUnlock()
	c, ok := cs.caches[name]
	return c, ok
}

// Receive applies a write another node published to its cache, when this node
// holds it.
func (cs *Copies) Receive(w *cachev1.Write) {
	if c, ok := cs.held(w.GetCache()); ok {
		c.Apply(w)
	}
}

var errNotHeld = errors.New("cache: this node holds no copy of that cache")

func (cs *Copies) Copy(_ context.Context, req *connect.Request[cachev1.CopyRequest], stream *connect.ServerStream[cachev1.Write]) error {
	c, ok := cs.held(req.Msg.GetCache())
	if !ok {
		return connect.NewError(connect.CodeNotFound, errNotHeld)
	}
	for _, w := range c.Writes() {
		if err := stream.Send(w); err != nil {
			return err
		}
	}
	return nil
}

// Pubsub is Links between one service's nodes. A write is published on the
// service's topic, and a copy is pulled from each node that serves the service's
// protocol, as discovery knows them.
type Pubsub struct {
	node     peer.Node
	protocol protocol.ID
	find     service.Finder
	topic    string
}

var _ Links = (*Pubsub)(nil)

// Topic is the pubsub topic a service's caches are written on.
func Topic(p protocol.ID) string { return string(p) + "/caches" }

// Linked is Links between the nodes serving p, the writes they publish handed to
// copies until ctx ends. A write published on this node is handed to them too:
// two services on one node each hold a copy, and a copy's own write handed back is
// nothing, as it orders after nothing it holds.
func Linked(ctx context.Context, node peer.Node, p protocol.ID, find service.Finder, copies *Copies) (*Pubsub, error) {
	l := &Pubsub{node: node, protocol: p, find: find, topic: Topic(p)}
	err := node.PubSubSubscribeContext(ctx, l.topic, func(msg *pubsub.Message) {
		w := new(cachev1.Write)
		if codec.Decode(msg.GetData(), w) == nil {
			copies.Receive(w)
		}
	}, func(error) {})
	if err != nil {
		return nil, fmt.Errorf("cache: subscribing to %s: %w", l.topic, err)
	}
	return l, nil
}

func (l *Pubsub) Publish(ctx context.Context, w *cachev1.Write) error {
	b, err := w.MarshalVT()
	if err != nil {
		return err
	}
	return l.node.PubSubPublish(ctx, l.topic, b)
}

// Pull is what every other node serving the protocol holds of cache. A node that
// does not answer, or holds no copy, is left to the next resync; it is an error
// only when nodes were found and none answered.
func (l *Pubsub) Pull(ctx context.Context, cache string) ([]*cachev1.Write, error) {
	var (
		out      []*cachev1.Write
		failed   []error
		answered bool
	)
	for _, id := range l.find.Find(l.protocol).Known() {
		if id == l.node.ID() {
			continue
		}
		ws, err := l.pull(ctx, id, cache)
		switch {
		case connect.CodeOf(err) == connect.CodeNotFound:
			answered = true
		case err != nil:
			failed = append(failed, fmt.Errorf("%s: %w", id, err))
		default:
			answered = true
			out = append(out, ws...)
		}
	}
	if !answered && len(failed) > 0 {
		return nil, fmt.Errorf("cache: no copy of %s answered: %w", cache, errors.Join(failed...))
	}
	return out, nil
}

func (l *Pubsub) pull(ctx context.Context, id libp2ppeer.ID, cache string) ([]*cachev1.Write, error) {
	conn, err := rpc.NewClient(l.node.Host(), id, l.protocol)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stream, err := cachev1connect.NewCacheSyncServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Copy(ctx, connect.NewRequest(&cachev1.CopyRequest{Cache: cache}))
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var out []*cachev1.Write
	for stream.Receive() {
		out = append(out, stream.Msg())
	}
	return out, stream.Err()
}
