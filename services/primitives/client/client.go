// Package client is how other services reach the primitives service: its protocol,
// its refusals and the statuses they travel as, the seams the compute tier holds,
// and the client itself.
package client

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/proto/codec"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// Protocol is the libp2p protocol id the primitives service listens on.
var Protocol = rpc.Protocol(primitivesv1connect.PrimitivesServiceName)

// The client answers the compute tier's Queues and Logs seams by asking the service,
// so a worker holds no queues and no logs. Only the grant's handle is sent; the
// service reads the declaration itself, so a worker cannot describe a queue into
// something else.

// Consumers is the claim/settle seam a dispatcher uses. Not a host function: claiming
// an item and invoking a workload with it is the worker's; this service defines the
// seam.
type Consumers interface {
	// Claim hands out up to max items. An empty answer means nothing is
	// deliverable, which is NOT an empty queue.
	Claim(ctx context.Context, grant invoke.Grant, max int) ([]Delivery, error)

	// Settle ends one delivery: done discards the item, and not-done gives it
	// back now rather than waiting out the visibility timeout.
	Settle(ctx context.Context, grant invoke.Grant, delivery Delivery, done bool) error

	// Depth is what a queue and its dead letter hold, for an operator asking.
	Depth(ctx context.Context, grant invoke.Grant) (Depth, error)

	// HandOn sends data to the queue to names under the id and run of the delivery
	// from, with its horizon. That queue holds that run of the id once it has acked
	// it, until the horizon and a little after for a send on its way, so from coming
	// back then and sending again is a no-op rather than the work a second time. A
	// later run of the id is another item there, never held by this one.
	HandOn(ctx context.Context, to invoke.Grant, from Delivery, data []byte) error
}

// Sending is one item on its way to a queue: a send, a start, or a delivery a
// consumer hands on.
type Sending struct {
	ID   string
	Data []byte

	// Run is the run a delivery handed on is part of. Zero is no run.
	Run uint64

	// Horizon, for a delivery handed on, is that delivery's: the queue holds the
	// item past its ack until then and a little after. For a start it is how long
	// the starter can ask again: a start until then, and a little after, is the run
	// the first one began. Zero is now.
	Horizon time.Time

	// Start begins a run of ID, which the queue numbers. A start names no run.
	Start bool
}

// HandingOn is data handed on from the delivery from: under its id and run, with
// its horizon.
func HandingOn(from Delivery, data []byte) Sending {
	return Sending{ID: from.ID, Data: data, Run: from.Run, Horizon: from.Horizon}
}

// Caches is the cache seam: one entry at a time of the cache a grant names. A miss
// carries pkg/invoke/wasm's ErrNotFound, a value larger than the whole cache its
// ErrTooLarge.
type Caches interface {
	CacheGet(ctx context.Context, grant invoke.Grant, key string) ([]byte, error)
	CachePut(ctx context.Context, grant invoke.Grant, key string, value []byte) error
	CacheDelete(ctx context.Context, grant invoke.Grant, key string) error
	CacheList(ctx context.Context, grant invoke.Grant, prefix string) ([]string, error)
}

// Clocks is the tasking seam: one window of the clock, handed to a node that
// generates and distributes what it owes.
type Clocks interface {
	// CronTask hands the window `(since, upto]` to this node. A refusal is a
	// window nothing spent: the leader hands it out again, widened.
	CronTask(ctx context.Context, since, upto time.Time) error
}

// Delivery is one handing-out of one item, in this service's vocabulary rather
// than pkg/queue's — so a consumer reaching the service over the wire and one
// reaching it in-process hold the same value.
type Delivery struct {
	ID string

	// Run is the run the item is part of: a consumer handing the item on sends it
	// with the id, through HandOn. Zero is no run.
	Run uint64

	Data     []byte
	Attempt  uint32
	Deadline time.Time

	// Token identifies THIS delivery and must round-trip verbatim. A settle
	// carrying a token the queue no longer holds is refused, which is the only
	// thing stopping a consumer whose claim expired from acknowledging work that
	// has since been given to somebody else.
	Token string

	// Horizon is the latest this item can still be out with a consumer if every
	// attempt it has left fails. A consumer handing the item on passes the delivery
	// to HandOn, which sends it.
	Horizon time.Time
}

// Depth is what a queue holds. It is observability and never a decision: it
// reads local state without a barrier, so on a follower it lags.
type Depth struct {
	Ready   uint64
	Claimed uint64

	// Dead is what the queue's dead letter holds. It is reported beside the
	// other two because a dead letter is not a declared resource — nothing can
	// name it — so this is the only way anybody sees one at all.
	Dead uint64
}

// Client is the primitives service as a client on a node reaches it: the node itself
// when it runs primitives, else a node its discovery finds.
type Client struct {
	node  taupeer.Node
	reach *rpc.Reacher[*Remote]
}

// New is the primitives service as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, reach: service.Reach(n, Protocol, remotes{})}
}

// At is the primitives node id.
func (c *Client) At(id libp2ppeer.ID) (*Remote, error) { return remotes{}.Dial(c.node.Host(), id) }

// Now is the primitives node reached now, waited for while none answers.
func (c *Client) Now(ctx context.Context) (*Remote, error) { return c.reach.Now(ctx) }

// Close releases the stream to the node reached.
func (c *Client) Close() error { return c.reach.Close() }

// Remote is one primitives node. Which node holds the namespace is the caller's
// routing question.
type Remote struct {
	conn *rpc.Client
	svc  primitivesv1connect.PrimitivesServiceClient
}

// remotes dials primitives nodes.
type remotes struct{}

func (remotes) Dial(h host.Host, at libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{
		conn: conn,
		svc:  primitivesv1connect.NewPrimitivesServiceClient(conn.HTTP(), conn.URL(), codec.Option()),
	}, nil
}

func (c *Remote) Close() error { c.conn.Close(); return nil }

var (
	_ wasmtier.Queues = (*Remote)(nil)
	_ wasmtier.Logs   = (*Remote)(nil)
	_ Consumers       = (*Remote)(nil)
	_ Clocks          = (*Remote)(nil)
	_ Caches          = (*Remote)(nil)
)

// CronTask hands one window to the node this client reaches.
func (c *Remote) CronTask(ctx context.Context, since, upto time.Time) error {
	_, err := c.svc.CronTask(ctx, hopped(ctx, &primitivesv1.CronTaskRequest{
		Since: since.Unix(), Upto: upto.Unix(),
	}))
	return taskError(err)
}

// HopHeader carries how many nodes a call has been sent through: the call's route,
// not its content.
const HopHeader = "Tau-Primitives-Hops"

type hopsKey struct{}

// WithHops is ctx carrying how far the call being served has come.
func WithHops(ctx context.Context, hops int) context.Context {
	return context.WithValue(ctx, hopsKey{}, hops)
}

// HopsOf is how far the call being served has come. Zero is a call that started on
// this node.
func HopsOf(ctx context.Context) int {
	hops, _ := ctx.Value(hopsKey{}).(int)
	return hops
}

// hopped is a request carrying how many nodes it has come through, read off the
// context so a forwarding node cannot forget it: a tasking, and every write, which a
// node not holding the namespace's writer sends on once.
func hopped[T any](ctx context.Context, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	req.Header().Set(HopHeader, strconv.Itoa(HopsOf(ctx)+1))
	return req
}

func (c *Remote) Send(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return c.Enqueue(ctx, grant, Sending{ID: id, Data: data})
}

func (c *Remote) Start(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return c.Enqueue(ctx, grant, Sending{ID: id, Data: data, Start: true})
}

func (c *Remote) HandOn(ctx context.Context, to invoke.Grant, from Delivery, data []byte) error {
	return c.Enqueue(ctx, to, HandingOn(from, data))
}

// Enqueue sends one item to the queue to names, as the item travels: a send, a
// start, or a delivery handed on.
func (c *Remote) Enqueue(ctx context.Context, to invoke.Grant, s Sending) error {
	ref, err := RefOf(to)
	if err != nil {
		return err
	}
	_, err = c.svc.QueueSend(ctx, hopped(ctx, &primitivesv1.QueueSendRequest{
		Ref: ref, Id: s.ID, Data: s.Data, Horizon: unixNanos(s.Horizon), Run: s.Run, Start: s.Start,
	}))
	return remoteError(err)
}

func (c *Remote) Claim(ctx context.Context, grant invoke.Grant, max int) ([]Delivery, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return nil, err
	}
	out, err := c.svc.QueueClaim(ctx, hopped(ctx, &primitivesv1.QueueClaimRequest{
		Ref: ref, Max: uint32(max),
	}))
	if err != nil {
		return nil, remoteError(err)
	}

	claimed := make([]Delivery, 0, len(out.Msg.GetDeliveries()))
	for _, one := range out.Msg.GetDeliveries() {
		claimed = append(claimed, DeliveryFrom(one))
	}
	return claimed, nil
}

func (c *Remote) Settle(ctx context.Context, grant invoke.Grant, delivery Delivery, done bool) error {
	ref, err := RefOf(grant)
	if err != nil {
		return err
	}
	_, err = c.svc.QueueSettle(ctx, hopped(ctx, &primitivesv1.QueueSettleRequest{
		Ref: ref, Delivery: DeliveryTo(delivery), Done: done,
	}))
	return remoteError(err)
}

func (c *Remote) Depth(ctx context.Context, grant invoke.Grant) (Depth, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return Depth{}, err
	}
	out, err := c.svc.QueueDepth(ctx, connect.NewRequest(ref))
	if err != nil {
		return Depth{}, remoteError(err)
	}
	return Depth{
		Ready: out.Msg.GetReady(), Claimed: out.Msg.GetClaimed(), Dead: out.Msg.GetDead(),
	}, nil
}

func (c *Remote) Append(ctx context.Context, grant invoke.Grant, id string, data []byte) (string, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return "", err
	}
	out, err := c.svc.LogAppend(ctx, hopped(ctx, &primitivesv1.LogAppendRequest{
		Ref: ref, Id: id, Data: data,
	}))
	if err != nil {
		return "", remoteError(err)
	}
	return out.Msg.GetCursor(), nil
}

func (c *Remote) Read(ctx context.Context, grant invoke.Grant, after string, limit uint32) ([]wasmtier.Record, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return nil, err
	}
	out, err := c.svc.LogRead(ctx, connect.NewRequest(&primitivesv1.LogReadRequest{
		Ref: ref, After: after, Limit: limit,
	}))
	if err != nil {
		return nil, remoteError(err)
	}

	records := make([]wasmtier.Record, 0, len(out.Msg.GetRecords()))
	for _, one := range out.Msg.GetRecords() {
		records = append(records, wasmtier.Record{
			Cursor: one.GetCursor(), At: one.GetAt(), Data: one.GetData(),
		})
	}
	return records, nil
}

func (c *Remote) CacheGet(ctx context.Context, grant invoke.Grant, key string) ([]byte, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return nil, err
	}
	out, err := c.svc.CacheGet(ctx, hopped(ctx, &primitivesv1.CacheKey{Ref: ref, Key: key}))
	if err != nil {
		return nil, CacheArm(remoteError(err))
	}
	return out.Msg.GetValue(), nil
}

func (c *Remote) CachePut(ctx context.Context, grant invoke.Grant, key string, value []byte) error {
	ref, err := RefOf(grant)
	if err != nil {
		return err
	}
	_, err = c.svc.CachePut(ctx, hopped(ctx, &primitivesv1.CachePutRequest{Ref: ref, Key: key, Value: value}))
	return CacheArm(remoteError(err))
}

func (c *Remote) CacheDelete(ctx context.Context, grant invoke.Grant, key string) error {
	ref, err := RefOf(grant)
	if err != nil {
		return err
	}
	_, err = c.svc.CacheDelete(ctx, hopped(ctx, &primitivesv1.CacheKey{Ref: ref, Key: key}))
	return CacheArm(remoteError(err))
}

func (c *Remote) CacheList(ctx context.Context, grant invoke.Grant, prefix string) ([]string, error) {
	ref, err := RefOf(grant)
	if err != nil {
		return nil, err
	}
	out, err := c.svc.CacheList(ctx, hopped(ctx, &primitivesv1.CacheListRequest{Ref: ref, Prefix: prefix}))
	if err != nil {
		return nil, CacheArm(remoteError(err))
	}
	return out.Msg.GetKeys(), nil
}

// RefOf takes a grant's handle (project, environment, resource id, and the instance
// the compute tier appended when the resource holds many) apart, refused here rather
// than sent as empty strings for the service to reject.
func RefOf(grant invoke.Grant) (*primitivesv1.Ref, error) {
	parts := strings.Split(grant.Handle, "/")
	if len(parts) != 3 && len(parts) != 4 {
		return nil, fmt.Errorf("%w: %q is not project/environment/id[/instance]", ErrNoID, grant.Handle)
	}
	ref := &primitivesv1.Ref{Project: parts[0], Environment: parts[1], Id: parts[2]}
	if len(parts) == 4 {
		if parts[3] == "" {
			return nil, fmt.Errorf("%w: %q names an empty instance", ErrNoInstance, grant.Handle)
		}
		ref.Instance = parts[3]
	}
	return ref, Valid(ref)
}

// Valid refuses a Ref with a hole in it, naming the missing part. A separator in a
// segment is refused: the service builds raft keys and queue names from these, and a
// cache's prefix carries the instance.
func Valid(ref *primitivesv1.Ref) error {
	switch {
	case ref.GetProject() == "":
		return ErrNoProject
	case ref.GetEnvironment() == "":
		return ErrNoEnvironment
	case ref.GetId() == "":
		return ErrNoID
	}

	for what, segment := range map[string]string{
		"project": ref.GetProject(), "environment": ref.GetEnvironment(), "id": ref.GetId(), "instance": ref.GetInstance(),
	} {
		if strings.ContainsAny(segment, "/") {
			return fmt.Errorf("%w: %s %q carries a separator", ErrNoID, what, segment)
		}
	}
	return nil
}

// DeliveryTo is d as it crosses the wire.
func DeliveryTo(d Delivery) *primitivesv1.Delivery {
	return &primitivesv1.Delivery{
		Id: d.ID, Run: d.Run, Data: d.Data, Attempt: d.Attempt,
		Deadline: unixNanos(d.Deadline), Token: d.Token, Horizon: unixNanos(d.Horizon),
	}
}

// SendingFrom is the send a request carries, read off the wire.
func SendingFrom(send *primitivesv1.QueueSendRequest) Sending {
	return Sending{
		ID: send.GetId(), Data: send.GetData(), Run: send.GetRun(),
		Horizon: nanos(send.GetHorizon()), Start: send.GetStart(),
	}
}

// DeliveryFrom is the wire's delivery.
func DeliveryFrom(d *primitivesv1.Delivery) Delivery {
	return Delivery{
		ID: d.GetId(), Run: d.GetRun(), Data: d.GetData(), Attempt: d.GetAttempt(),
		Deadline: nanos(d.GetDeadline()), Token: d.GetToken(), Horizon: nanos(d.GetHorizon()),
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

// nanos reads a deadline off the wire. Zero is a delivery with no deadline
// rather than one due at the epoch, which is the difference between "not
// claimed" and "expired fifty years ago".
func nanos(at int64) time.Time {
	if at == 0 {
		return time.Time{}
	}
	return time.Unix(0, at)
}
