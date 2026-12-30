package primitives

import (
	"context"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// seam is every call the compute tier makes of this service, in this process or over
// the wire.
type seam interface {
	wasmtier.Queues
	wasmtier.Logs
	primitivesclient.Consumers
	primitivesclient.Caches
	primitivesclient.Clocks
}

var (
	_ seam = (*Tier)(nil)
	_ seam = (*primitivesclient.Remote)(nil)
)

// resend is which answers a test's caller sends again, paced as a node's clients pace
// it.
type resend interface {
	again(err error) bool
}

// asAGuest sends again what this service's contract says to ask again of any call
// (primitivesclient.Writes, but for an answer lost on its way back, which only a write
// carrying an id is asked again after), and nothing else.
type asAGuest struct{}

func (asAGuest) again(err error) bool { return primitivesclient.Writes{}.Again(err) && !rpc.Lost(err) }

// unavailableOnly sends again what every service's contract says to send again,
// Unavailable or unreached, and nothing else. In process this service's refusals carry
// no code, so each reaches the test; over the wire those of them that are Unavailable
// are sent again too, and a case asserting one reads it off a call the network carried
// intact.
type unavailableOnly struct{}

func (unavailableOnly) again(err error) bool { return rpctest.SendAgain(err) }

// caller is a seam as a test's caller reaches it.
type caller struct {
	t      testing.TB
	seam   seam
	resend resend
}

// Guest is this node's tier as a guest calls it.
func (h *harness) Guest() caller { return caller{t: h.t, seam: h.Local(), resend: asAGuest{}} }

// Answers is this node's tier answering for itself, for a test asserting one of its
// refusals: only what every wire says to send again is.
func (h *harness) Answers() caller { return caller{t: h.t, seam: h.Local(), resend: unavailableOnly{}} }

// guestOf is s as a guest calls it.
func guestOf(t testing.TB, s seam) caller { return caller{t: t, seam: s, resend: asAGuest{}} }

// answersOf is s answering for itself, as Answers is.
func answersOf(t testing.TB, s seam) caller { return caller{t: t, seam: s, resend: unavailableOnly{}} }

// sent is call's first answer r does not send again, or the last once the retry runs
// out.
func sent[T any](c caller, call func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	rpc.Retry{}.Do(c.t.Context(), func() error {
		v, err = call()
		if c.resend.again(err) {
			return err
		}
		return nil
	})
	return v, err
}

func (c caller) done(call func() error) error {
	_, err := sent(c, func() (bool, error) { return true, call() })
	return err
}

func (c caller) CronTask(ctx context.Context, since, upto time.Time) error {
	return c.done(func() error { return c.seam.CronTask(ctx, since, upto) })
}

func (c caller) Send(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return c.done(func() error { return c.seam.Send(ctx, grant, id, data) })
}

func (c caller) Start(ctx context.Context, grant invoke.Grant, id string, data []byte) error {
	return c.done(func() error { return c.seam.Start(ctx, grant, id, data) })
}

func (c caller) HandOn(ctx context.Context, to invoke.Grant, from Delivery, data []byte) error {
	return c.done(func() error { return c.seam.HandOn(ctx, to, from, data) })
}

func (c caller) Claim(ctx context.Context, grant invoke.Grant, max int) ([]Delivery, error) {
	return sent(c, func() ([]Delivery, error) { return c.seam.Claim(ctx, grant, max) })
}

func (c caller) Settle(ctx context.Context, grant invoke.Grant, delivery Delivery, ok bool) error {
	return c.done(func() error { return c.seam.Settle(ctx, grant, delivery, ok) })
}

func (c caller) Depth(ctx context.Context, grant invoke.Grant) (Depth, error) {
	return sent(c, func() (Depth, error) { return c.seam.Depth(ctx, grant) })
}

func (c caller) Append(ctx context.Context, grant invoke.Grant, id string, data []byte) (string, error) {
	return sent(c, func() (string, error) { return c.seam.Append(ctx, grant, id, data) })
}

func (c caller) Read(ctx context.Context, grant invoke.Grant, after string, limit uint32) ([]wasmtier.Record, error) {
	return sent(c, func() ([]wasmtier.Record, error) { return c.seam.Read(ctx, grant, after, limit) })
}

func (c caller) CacheGet(ctx context.Context, grant invoke.Grant, key string) ([]byte, error) {
	return sent(c, func() ([]byte, error) { return c.seam.CacheGet(ctx, grant, key) })
}

func (c caller) CachePut(ctx context.Context, grant invoke.Grant, key string, value []byte) error {
	return c.done(func() error { return c.seam.CachePut(ctx, grant, key, value) })
}

func (c caller) CacheDelete(ctx context.Context, grant invoke.Grant, key string) error {
	return c.done(func() error { return c.seam.CacheDelete(ctx, grant, key) })
}

func (c caller) CacheList(ctx context.Context, grant invoke.Grant, prefix string) ([]string, error) {
	return sent(c, func() ([]string, error) { return c.seam.CacheList(ctx, grant, prefix) })
}

// pass is one turn of the lifecycle pass that read the declarations it walked. A pass
// the network faulted between this node and manifests retained nothing it could not
// resolve, and the service's next tick runs it again, so the turn is taken again until
// one ran intact. What a faulted pass did is checked by what the case asserts after:
// a record it dropped wrongly does not come back.
func (h *harness) pass(t *testing.T) {
	t.Helper()
	for {
		before := h.net.mn.Faulted(h.in.ID(), h.net.manifests.ID())
		h.cycle(t.Context())
		if h.net.mn.Faulted(h.in.ID(), h.net.manifests.ID()) == before {
			return
		}
	}
}

// hop is a seam a test calls a queue through, and the two nodes whose network each
// call crosses on its way to the writer.
type hop struct {
	n        *network
	via      caller
	from, to libp2ppeer.ID
}

// faults is how many faults the network has made on the hop. It only grows.
func (h hop) faults() uint64 { return h.n.mn.Faulted(h.from, h.to) }

// claim is the one item grant holds, claimed through the hop, asking for up to max,
// from writer, which leads. A claim whose answer the network lost holds its item until
// the visibility timeout, so on a run the network faulted that handed nothing out, the
// writer's clock is moved past it and the claim made again.
func (h hop) claim(t *testing.T, writer *harness, grant invoke.Grant, max int, visibility time.Duration) Delivery {
	t.Helper()
	for {
		before := h.faults()
		claimed, err := h.via.Claim(t.Context(), grant, max)
		require.NoError(t, err)
		require.LessOrEqual(t, len(claimed), 1, "a queue of one item handed out more")
		if len(claimed) == 1 {
			return claimed[0]
		}
		require.NotEqual(t, before, h.faults(), "a claim the network carried intact found nothing")
		writer.clock.advance(visibility)
	}
}

// settle acknowledges delivery through the hop. A settle whose answer the network lost
// ran, so sent again it finds its delivery gone; one the network carried intact is
// answered.
func (h hop) settle(t *testing.T, grant invoke.Grant, delivery Delivery) {
	t.Helper()
	before := h.faults()
	err := h.via.Settle(t.Context(), grant, delivery, true)
	if err == nil {
		return
	}
	require.NotEqual(t, before, h.faults(), "a settle the network carried intact was refused: %s", err)
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
}
