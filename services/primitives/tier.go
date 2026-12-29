package primitives

import (
	"context"
	"time"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/services/primitives/client"
)

// Local is this service as the compute tier's seam, with no stream; a node not
// running the service uses the client.
func (s *server) Local() *Tier { return &Tier{service: s} }

// Tier answers every seam a compute node needs, in this process.
type Tier struct{ service *server }

var (
	_ wasmtier.Queues  = (*Tier)(nil)
	_ wasmtier.Logs    = (*Tier)(nil)
	_ client.Consumers = (*Tier)(nil)
	_ client.Clocks    = (*Tier)(nil)
	_ client.Caches    = (*Tier)(nil)
)

// CronTask takes one window of the clock in this process, through crons.accept with a
// hop count of zero.
func (t *Tier) CronTask(ctx context.Context, since, upto time.Time) error {
	return t.service.crons.accept(ctx, since, upto)
}

// Every method below adapts the grant to the one implementation in service.go, as
// rpc.go's handlers adapt a Ref, so the local and remote arms agree by construction.

func (t *Tier) Send(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return t.enqueue(ctx, grant, client.Sending{ID: id, Data: data})
}

func (t *Tier) Start(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return t.enqueue(ctx, grant, client.Sending{ID: id, Data: data, Start: true})
}

func (t *Tier) HandOn(ctx context.Context, to invoke.Grant, from Delivery, data []byte) error {
	return t.enqueue(ctx, to, client.HandingOn(from, data))
}

func (t *Tier) enqueue(ctx context.Context, to invoke.Grant, s client.Sending) error {
	at, err := addressFrom(to.Handle)
	if err != nil {
		return client.TierError(err)
	}
	err = t.service.send(ctx, at, s)
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) error { return c.Enqueue(ctx, to, s) }); sent {
		return there
	}
	return client.TierError(err)
}

func (t *Tier) Claim(ctx context.Context, grant invoke.Grant, max int) ([]Delivery, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return nil, client.TierError(err)
	}
	claimed, err := t.service.claim(ctx, at, max)
	var leaders []Delivery
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) (e error) { leaders, e = c.Claim(ctx, grant, max); return e }); sent {
		return leaders, there
	}
	return claimed, client.TierError(err)
}

func (t *Tier) Settle(ctx context.Context, grant invoke.Grant, delivery Delivery, done bool) error {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return client.TierError(err)
	}
	err = t.service.settle(ctx, at, delivery, done)
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) error { return c.Settle(ctx, grant, delivery, done) }); sent {
		return there
	}
	return client.TierError(err)
}

func (t *Tier) Depth(ctx context.Context, grant invoke.Grant) (Depth, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return Depth{}, client.TierError(err)
	}
	depth, err := t.service.depth(ctx, at)
	return depth, client.TierError(err)
}

func (t *Tier) Append(ctx context.Context, grant invoke.Grant, id string, data []byte) (string, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return "", client.TierError(err)
	}
	cursor, err := t.service.appendRecord(ctx, at, id, data)
	var leaders string
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) (e error) { leaders, e = c.Append(ctx, grant, id, data); return e }); sent {
		return leaders, there
	}
	return cursor, client.TierError(err)
}

func (t *Tier) Read(ctx context.Context, grant invoke.Grant, after string, limit uint32) ([]wasmtier.Record, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return nil, client.TierError(err)
	}
	read, err := t.service.readRecords(ctx, at, after, limit)
	return read, client.TierError(err)
}

func (t *Tier) CacheGet(ctx context.Context, grant invoke.Grant, key string) ([]byte, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return nil, client.CacheArm(client.TierError(err))
	}
	value, err := t.service.cacheGet(ctx, at, key)
	var leaders []byte
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) (e error) { leaders, e = c.CacheGet(ctx, grant, key); return e }); sent {
		return leaders, there
	}
	return value, client.CacheArm(client.TierError(err))
}

func (t *Tier) CachePut(ctx context.Context, grant invoke.Grant, key string, value []byte) error {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return client.CacheArm(client.TierError(err))
	}
	err = t.service.cachePut(ctx, at, key, value)
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) error { return c.CachePut(ctx, grant, key, value) }); sent {
		return there
	}
	return client.CacheArm(client.TierError(err))
}

func (t *Tier) CacheDelete(ctx context.Context, grant invoke.Grant, key string) error {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return client.CacheArm(client.TierError(err))
	}
	err = t.service.cacheDelete(ctx, at, key)
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) error { return c.CacheDelete(ctx, grant, key) }); sent {
		return there
	}
	return client.CacheArm(client.TierError(err))
}

func (t *Tier) CacheList(ctx context.Context, grant invoke.Grant, prefix string) ([]string, error) {
	at, err := addressFrom(grant.Handle)
	if err != nil {
		return nil, client.CacheArm(client.TierError(err))
	}
	keys, err := t.service.cacheList(ctx, at, prefix)
	var leaders []string
	if sent, there := t.service.onLeader(ctx, err, func(c *client.Remote) (e error) { leaders, e = c.CacheList(ctx, grant, prefix); return e }); sent {
		return leaders, there
	}
	return keys, client.CacheArm(client.TierError(err))
}
