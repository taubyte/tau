package primitives

import (
	"context"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1/cachev1connect"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// The wire surface. Every handler is an adapter: decode the address off the Ref,
// call the same Service method the compute tier calls, encode the refusal. No handler
// validates an address (address.valid is the one check). CronTask carries no Ref: a
// window names a stretch of the clock, so it routes rather than resolves.

// mount is the one handler rpc.Listen serves.
func (s *server) mount() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(primitivesv1connect.NewPrimitivesServiceHandler(&handler{s}, codec.Option()))
	mux.Handle(cachev1connect.NewCacheSyncServiceHandler(s.caches.copies, codec.Option()))
	return counting{h: mux, n: &s.handling}
}

type handler struct{ s *server }

var _ primitivesv1connect.PrimitivesServiceHandler = (*handler)(nil)

func (h *handler) QueueSend(ctx context.Context, req *connect.Request[primitivesv1.QueueSendRequest]) (*connect.Response[primitivesv1.Empty], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	err := h.s.send(ctx, at, req.Msg.GetId(), req.Msg.GetData())
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) error { return c.Send(ctx, at.grant(), req.Msg.GetId(), req.Msg.GetData()) }); sent {
		err = there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

// QueueClaim hands items out exclusively. An empty answer is not a refusal: the
// queue may still hold items that are delayed, backing off, or claimed by
// somebody else.
func (h *handler) QueueClaim(ctx context.Context, req *connect.Request[primitivesv1.QueueClaimRequest]) (*connect.Response[primitivesv1.Deliveries], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	claimed, err := h.s.claim(ctx, at, int(req.Msg.GetMax()))
	var leaders []Delivery
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) (e error) { leaders, e = c.Claim(ctx, at.grant(), int(req.Msg.GetMax())); return e }); sent {
		claimed, err = leaders, there
	}
	if err != nil {
		return nil, wire(err)
	}

	out := make([]*primitivesv1.Delivery, 0, len(claimed))
	for _, one := range claimed {
		out = append(out, deliveryTo(one))
	}
	return connect.NewResponse(&primitivesv1.Deliveries{Deliveries: out}), nil
}

func (h *handler) QueueSettle(ctx context.Context, req *connect.Request[primitivesv1.QueueSettleRequest]) (*connect.Response[primitivesv1.Empty], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	err := h.s.settle(ctx, at, deliveryFrom(req.Msg.GetDelivery()), req.Msg.GetDone())
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) error {
		return c.Settle(ctx, at.grant(), deliveryFrom(req.Msg.GetDelivery()), req.Msg.GetDone())
	}); sent {
		err = there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (h *handler) QueueDepth(ctx context.Context, req *connect.Request[primitivesv1.Ref]) (*connect.Response[primitivesv1.QueueDepthValue], error) {
	depth, err := h.s.depth(ctx, addressOf(req.Msg))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.QueueDepthValue{
		Ready: depth.Ready, Claimed: depth.Claimed, Dead: depth.Dead,
	}), nil
}

func (h *handler) LogAppend(ctx context.Context, req *connect.Request[primitivesv1.LogAppendRequest]) (*connect.Response[primitivesv1.LogCursor], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	cursor, err := h.s.appendRecord(ctx, at, req.Msg.GetData())
	var leaders string
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) (e error) { leaders, e = c.Append(ctx, at.grant(), req.Msg.GetData()); return e }); sent {
		cursor, err = leaders, there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.LogCursor{Cursor: cursor}), nil
}

func (h *handler) LogRead(ctx context.Context, req *connect.Request[primitivesv1.LogReadRequest]) (*connect.Response[primitivesv1.LogRecords], error) {
	read, err := h.s.readRecords(ctx, addressOf(req.Msg.GetRef()), req.Msg.GetAfter(), req.Msg.GetLimit())
	if err != nil {
		return nil, wire(err)
	}

	out := make([]*primitivesv1.LogRecord, 0, len(read))
	for _, record := range read {
		out = append(out, &primitivesv1.LogRecord{
			Cursor: record.Cursor, At: record.At, Data: record.Data,
		})
	}
	return connect.NewResponse(&primitivesv1.LogRecords{Records: out}), nil
}

func (h *handler) CacheGet(ctx context.Context, req *connect.Request[primitivesv1.CacheKey]) (*connect.Response[primitivesv1.CacheValue], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	value, err := h.s.cacheGet(ctx, at, req.Msg.GetKey())
	var leaders []byte
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) (e error) { leaders, e = c.CacheGet(ctx, at.grant(), req.Msg.GetKey()); return e }); sent {
		value, err = leaders, there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.CacheValue{Value: value}), nil
}

func (h *handler) CachePut(ctx context.Context, req *connect.Request[primitivesv1.CachePutRequest]) (*connect.Response[primitivesv1.Empty], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	err := h.s.cachePut(ctx, at, req.Msg.GetKey(), req.Msg.GetValue())
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) error { return c.CachePut(ctx, at.grant(), req.Msg.GetKey(), req.Msg.GetValue()) }); sent {
		err = there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (h *handler) CacheDelete(ctx context.Context, req *connect.Request[primitivesv1.CacheKey]) (*connect.Response[primitivesv1.Empty], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	err := h.s.cacheDelete(ctx, at, req.Msg.GetKey())
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) error { return c.CacheDelete(ctx, at.grant(), req.Msg.GetKey()) }); sent {
		err = there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

func (h *handler) CacheList(ctx context.Context, req *connect.Request[primitivesv1.CacheListRequest]) (*connect.Response[primitivesv1.CacheKeys], error) {
	ctx = hopsIn(ctx, req.Header())
	at := addressOf(req.Msg.GetRef())
	keys, err := h.s.cacheList(ctx, at, req.Msg.GetPrefix())
	var leaders []string
	if sent, there := h.s.onLeader(ctx, err, func(c *Client) (e error) { leaders, e = c.CacheList(ctx, at.grant(), req.Msg.GetPrefix()); return e }); sent {
		keys, err = leaders, there
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.CacheKeys{Keys: keys}), nil
}

// CronTask takes one window of the clock. The answer is the whole of the
// re-tasking protocol: a refusal is a window the leader has not spent.
func (h *handler) CronTask(ctx context.Context, req *connect.Request[primitivesv1.CronTaskRequest]) (*connect.Response[primitivesv1.Empty], error) {
	// HOW FAR IT HAS COME IS READ HERE AND NOWHERE ELSE, so the one place that
	// decides whether this window may be sent on reads one number that can
	// never go down. See [hopsIn].
	ctx = hopsIn(ctx, req.Header())

	since, upto := windowOf(req.Msg)
	if err := h.s.crons.accept(ctx, since, upto); err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&primitivesv1.Empty{}), nil
}

// windowOf is the tasked stretch of the clock, in UTC.
//
// UTC BECAUSE THE WINDOW IS COMPARED AGAINST MINUTES THE LEADER TRUNCATED IN
// IT, and time.Unix answers in the receiving node's own zone — which would put
// a schedule's slot walk in whatever TZ the operator's shell had.
func windowOf(msg *primitivesv1.CronTaskRequest) (since, upto time.Time) {
	return time.Unix(msg.GetSince(), 0).UTC(), time.Unix(msg.GetUpto(), 0).UTC()
}

func deliveryTo(d Delivery) *primitivesv1.Delivery {
	return &primitivesv1.Delivery{
		Id: d.ID, Data: d.Data, Attempt: d.Attempt,
		Deadline: unixNanos(d.Deadline), Token: d.Token,
	}
}

// unixNanos is the half of the round trip [nanos] reads back. A delivery with
// no deadline travels as ZERO, which is the value nanos has an arm for —
// time.Time's own zero is year one, and UnixNano() on it is a large negative
// number that comes back as a deadline decades in the wrong direction.
func unixNanos(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UnixNano()
}

func deliveryFrom(d *primitivesv1.Delivery) Delivery {
	return Delivery{
		ID: d.GetId(), Data: d.GetData(), Attempt: d.GetAttempt(),
		Deadline: nanos(d.GetDeadline()), Token: d.GetToken(),
	}
}
