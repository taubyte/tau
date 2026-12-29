package primitive_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitives "github.com/taubyte/tau/services/primitives/client"
	"github.com/taubyte/tau/services/worker/primitive"
)

// The adapter alone: every call resolves the reach, a refusing reach refuses every
// call, and nothing is lost between the two schedule shapes. Which namespace an item
// lands in is node/'s test.

// answering stands in for whichever arm the reach handed back — this node's own
// primitives service, or a stream to one across the swarm. The backing cannot
// tell which it got, which is the whole point of the seam, so one double serves
// for both.
type answering struct {
	err error

	// retries is what the next appends answer, one each, before err does.
	retries []error

	sends    []sent
	claims   []claim
	settles  []settle
	depths   []invoke.Grant
	appends  []sent
	reads    []read
	delivery primitives.Delivery
	depth    primitives.Depth
	cursor   string
	records  []wasmtier.Record
	cached   []string
}

type sent struct {
	grant   invoke.Grant
	id      string
	run     uint64
	data    []byte
	horizon time.Time
	start   bool
}

type claim struct {
	grant invoke.Grant
	max   int
}

type settle struct {
	grant    invoke.Grant
	delivery primitives.Delivery
	done     bool
}

type read struct {
	grant invoke.Grant
	after string
	limit uint32
}

func (a *answering) Send(_ context.Context, grant invoke.Grant, id string, data []byte) error {
	a.sends = append(a.sends, sent{grant: grant, id: id, data: data})
	return a.err
}

func (a *answering) Start(_ context.Context, grant invoke.Grant, id string, data []byte) error {
	a.sends = append(a.sends, sent{grant: grant, id: id, data: data, start: true})
	return a.err
}

func (a *answering) HandOn(_ context.Context, to invoke.Grant, from primitives.Delivery, data []byte) error {
	a.sends = append(a.sends, sent{grant: to, id: from.ID, run: from.Run, data: data, horizon: from.Horizon})
	return a.err
}

func (a *answering) Claim(_ context.Context, grant invoke.Grant, max int) ([]primitives.Delivery, error) {
	a.claims = append(a.claims, claim{grant, max})
	return []primitives.Delivery{a.delivery}, a.err
}

func (a *answering) Settle(_ context.Context, grant invoke.Grant, delivery primitives.Delivery, done bool) error {
	a.settles = append(a.settles, settle{grant, delivery, done})
	return a.err
}

func (a *answering) Depth(_ context.Context, grant invoke.Grant) (primitives.Depth, error) {
	a.depths = append(a.depths, grant)
	return a.depth, a.err
}

func (a *answering) Append(_ context.Context, grant invoke.Grant, id string, data []byte) (string, error) {
	a.appends = append(a.appends, sent{grant: grant, id: id, data: data})
	if len(a.retries) > 0 {
		err := a.retries[0]
		a.retries = a.retries[1:]
		return "", err
	}
	return a.cursor, a.err
}

func (a *answering) Read(_ context.Context, grant invoke.Grant, after string, limit uint32) ([]wasmtier.Record, error) {
	a.reads = append(a.reads, read{grant, after, limit})
	return a.records, a.err
}

func (a *answering) CacheGet(_ context.Context, grant invoke.Grant, key string) ([]byte, error) {
	a.cached = append(a.cached, "get "+key+" "+grant.Handle)
	return []byte("v"), a.err
}

func (a *answering) CachePut(_ context.Context, grant invoke.Grant, key string, value []byte) error {
	a.cached = append(a.cached, "put "+key+"="+string(value)+" "+grant.Handle)
	return a.err
}

func (a *answering) CacheDelete(_ context.Context, grant invoke.Grant, key string) error {
	a.cached = append(a.cached, "delete "+key+" "+grant.Handle)
	return a.err
}

func (a *answering) CacheList(_ context.Context, grant invoke.Grant, prefix string) ([]string, error) {
	a.cached = append(a.cached, "list "+prefix+" "+grant.Handle)
	return []string{"k"}, a.err
}

// reaching is a Reach double: the arm it hands back, or a refusal, and a count
// of how often it was asked.
type reaching struct {
	seam  primitive.Seam
	err   error
	asked int
}

func (r *reaching) Now(context.Context) (primitive.Seam, error) {
	r.asked++
	if r.err != nil {
		return nil, r.err
	}
	return r.seam, nil
}

// jobs is what a grant carries: the deployment and the resource id, and nothing
// else. Everything about the queue itself is the service's read of the
// declaration.
func jobs() invoke.Grant {
	return invoke.Grant{Kind: "sync", Label: "jobs", Handle: "shop/prod/QmJobs"}
}

func backing(t *testing.T) (*primitive.Backing, *reaching, *answering) {
	t.Helper()

	service := &answering{}
	reach := &reaching{seam: service}
	b, err := primitive.New(reach)
	require.NoError(t, err)
	return b, reach, service
}

type namedCall struct {
	name string
	call func(context.Context, *primitive.Backing) error
}

// every call the seam carries, so the two rules below are asserted about all of
// them rather than about whichever one somebody wrote a test for.
func everyCall() []namedCall {
	return []namedCall{
		{"send", func(ctx context.Context, b *primitive.Backing) error {
			return b.Send(ctx, jobs(), "order-1", []byte("ship it"))
		}},
		{"start", func(ctx context.Context, b *primitive.Backing) error {
			return b.Start(ctx, jobs(), "order-1", []byte("ship it"))
		}},
		{"hand on", func(ctx context.Context, b *primitive.Backing) error {
			return b.HandOn(ctx, jobs(), primitives.Delivery{ID: "order-1", Run: 3, Horizon: time.Unix(1700000000, 0)}, []byte("ship it"))
		}},
		{"claim", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.Claim(ctx, jobs(), 4)
			return err
		}},
		{"settle", func(ctx context.Context, b *primitive.Backing) error {
			return b.Settle(ctx, jobs(), primitives.Delivery{ID: "order-1"}, true)
		}},
		{"depth", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.Depth(ctx, jobs())
			return err
		}},
		{"append", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.Append(ctx, jobs(), "record-1", []byte("first"))
			return err
		}},
		{"read", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.Read(ctx, jobs(), "", 10)
			return err
		}},
		{"cache get", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.CacheGet(ctx, jobs(), "k")
			return err
		}},
		{"cache put", func(ctx context.Context, b *primitive.Backing) error {
			return b.CachePut(ctx, jobs(), "k", []byte("v"))
		}},
		{"cache delete", func(ctx context.Context, b *primitive.Backing) error {
			return b.CacheDelete(ctx, jobs(), "k")
		}},
		{"cache list", func(ctx context.Context, b *primitive.Backing) error {
			_, err := b.CacheList(ctx, jobs(), "")
			return err
		}},
	}
}

func TestEveryCallResolvesTheReachAgain(t *testing.T) {
	for _, one := range everyCall() {
		t.Run(one.name, func(t *testing.T) {
			b, reach, _ := backing(t)

			require.NoError(t, one.call(t.Context(), b))
			require.NoError(t, one.call(t.Context(), b))
			require.Equal(t, 2, reach.asked, "the arm was resolved once and kept")
		})
	}
}

func TestAReachThatRefusesRefusesEveryCall(t *testing.T) {
	unreachable := errors.New("no primitives service is reachable")

	for _, one := range everyCall() {
		t.Run(one.name, func(t *testing.T) {
			service := &answering{}
			b, err := primitive.New(&reaching{seam: service, err: unreachable})
			require.NoError(t, err)

			require.ErrorIs(t, one.call(t.Context(), b), unreachable)
			require.Empty(t, service.sends)
			require.Empty(t, service.claims)
			require.Empty(t, service.settles)
			require.Empty(t, service.depths)
			require.Empty(t, service.appends)
			require.Empty(t, service.reads)
			require.Empty(t, service.cached)
		})
	}
}

func TestTheServicesOwnRefusalIsWhatTheCallerGets(t *testing.T) {
	refused := errors.New("that queue is not declared")

	for _, one := range everyCall() {
		t.Run(one.name, func(t *testing.T) {
			service := &answering{err: refused}
			b, err := primitive.New(&reaching{seam: service})
			require.NoError(t, err)

			got := one.call(t.Context(), b)
			require.ErrorIs(t, got, refused)
			require.Equal(t, refused, got, "the refusal was wrapped and dispatch matches it by name")
		})
	}
}

func TestABackingWithNoReachIsRefused(t *testing.T) {
	_, err := primitive.New(nil)
	require.Error(t, err)
	require.ErrorContains(t, err, "reach")
}

func TestASendCarriesWhatItWasHanded(t *testing.T) {
	b, _, service := backing(t)

	require.NoError(t, b.Send(t.Context(), jobs(), "order-1", []byte("ship it")))
	require.Len(t, service.sends, 1)
	require.Equal(t, jobs(), service.sends[0].grant)
	require.Equal(t, "order-1", service.sends[0].id)
	require.Equal(t, []byte("ship it"), service.sends[0].data)
}

func TestAHandOnCarriesTheRunAndTheHorizon(t *testing.T) {
	b, _, service := backing(t)
	horizon := time.Unix(1700000000, 0)

	from := primitives.Delivery{ID: "order-1", Run: 3, Data: []byte("what came in"), Horizon: horizon}
	require.NoError(t, b.HandOn(t.Context(), jobs(), from, []byte("ship it")))
	require.Equal(t, []sent{{grant: jobs(), id: "order-1", run: 3, data: []byte("ship it"), horizon: horizon}}, service.sends)
}

func TestAStartIsSentAsAStart(t *testing.T) {
	b, _, service := backing(t)

	require.NoError(t, b.Start(t.Context(), jobs(), "order-1", []byte("an order")))
	require.Equal(t, []sent{{grant: jobs(), id: "order-1", data: []byte("an order"), start: true}}, service.sends)
}

func TestAClaimCarriesItsCeilingAndAnswersWithTheItems(t *testing.T) {
	b, _, service := backing(t)
	service.delivery = primitives.Delivery{ID: "order-1", Data: []byte("ship it"), Attempt: 2, Token: "t"}

	got, err := b.Claim(t.Context(), jobs(), 1)
	require.NoError(t, err)
	require.Equal(t, []primitives.Delivery{service.delivery}, got)
	require.Equal(t, []claim{{jobs(), 1}}, service.claims)
}

func TestASettleCarriesTheDeliveryAndTheVerdict(t *testing.T) {
	item := primitives.Delivery{ID: "order-1", Attempt: 3, Token: "round-trip-me", Deadline: time.Unix(1, 0)}

	for _, done := range []bool{true, false} {
		b, _, service := backing(t)

		require.NoError(t, b.Settle(t.Context(), jobs(), item, done))
		require.Len(t, service.settles, 1)
		require.Equal(t, item, service.settles[0].delivery)
		require.Equal(t, done, service.settles[0].done)
	}
}

func TestADepthAnswersWithWhatTheServiceHolds(t *testing.T) {
	b, _, service := backing(t)
	service.depth = primitives.Depth{Ready: 3, Claimed: 1, Dead: 2}

	got, err := b.Depth(t.Context(), jobs())
	require.NoError(t, err)
	require.Equal(t, primitives.Depth{Ready: 3, Claimed: 1, Dead: 2}, got)
	require.Equal(t, []invoke.Grant{jobs()}, service.depths)
}

func TestAnAppendAnswersWithItsCursor(t *testing.T) {
	b, _, service := backing(t)
	service.cursor = "00000000000000000001"

	got, err := b.Append(t.Context(), jobs(), "record-1", []byte("first"))
	require.NoError(t, err)
	require.Equal(t, "00000000000000000001", got)
	require.Equal(t, []sent{{grant: jobs(), id: "record-1", data: []byte("first")}}, service.appends)
}

func TestAnAppendThatMayHaveLandedIsAskedAgainWithTheSameID(t *testing.T) {
	b, _, service := backing(t)
	service.cursor = "00000000000000000001"
	service.retries = []error{
		connect.NewError(connect.CodeUnavailable, primitives.ErrUncertain),
		connect.NewError(connect.CodeAborted, primitives.ErrNotLeading),
	}

	got, err := b.Append(t.Context(), jobs(), "record-1", []byte("first"))
	require.NoError(t, err)
	require.Equal(t, "00000000000000000001", got)

	once := sent{grant: jobs(), id: "record-1", data: []byte("first")}
	require.Equal(t, []sent{once, once, once}, service.appends,
		"every attempt carries the one id, which is what lets the log store it once")
}

func TestAnAppendStopsAskingWhenItsCallerGoes(t *testing.T) {
	b, _, service := backing(t)
	uncertain := connect.NewError(connect.CodeUnavailable, primitives.ErrUncertain)
	service.retries = []error{uncertain, uncertain, uncertain}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := b.Append(ctx, jobs(), "record-1", []byte("first"))
	require.ErrorIs(t, err, primitives.ErrUncertain, "the caller is told the last answer")
	require.Len(t, service.appends, 1)
}

func TestAReadCarriesTheCursorAndTheLimit(t *testing.T) {
	b, _, service := backing(t)
	service.records = []wasmtier.Record{{Cursor: "2", At: 7, Data: []byte("second")}}

	got, err := b.Read(t.Context(), jobs(), "1", 10)
	require.NoError(t, err)
	require.Equal(t, service.records, got)
	require.Equal(t, []read{{jobs(), "1", 10}}, service.reads)
}

func TestACacheCallCarriesWhatItWasHanded(t *testing.T) {
	b, _, service := backing(t)
	ctx := t.Context()

	v, err := b.CacheGet(ctx, jobs(), "k")
	require.NoError(t, err)
	require.Equal(t, "v", string(v))
	require.NoError(t, b.CachePut(ctx, jobs(), "k", []byte("v")))
	require.NoError(t, b.CacheDelete(ctx, jobs(), "k"))
	keys, err := b.CacheList(ctx, jobs(), "p")
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, keys)
	require.Equal(t, []string{
		"get k shop/prod/QmJobs", "put k=v shop/prod/QmJobs", "delete k shop/prod/QmJobs", "list p shop/prod/QmJobs",
	}, service.cached)
}
