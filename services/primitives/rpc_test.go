package primitives

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// wired is the service on one instance and a client on another, over the network,
// answering for itself: what the network failed is sent again.
func wired(t *testing.T) (caller, *harness) {
	t.Helper()
	return wiredOn(t, newNetwork(t))
}

// wiredOn is the same on a network the case composed: one with a worker on it, for
// the tasking, which the queue and log cases have no use for.
func wiredOn(t *testing.T, n *network) (caller, *harness) {
	t.Helper()
	client, _, h := wiredFrom(t, n)
	return answersOf(t, client), h
}

// wiredFrom is the service and a client of it as they are, with the instance the
// client calls from, for a case that reads what the network did to its calls.
func wiredFrom(t *testing.T, n *network) (*primitivesclient.Remote, *servicetest.Instance, *harness) {
	t.Helper()
	h := startingIn(t, n, newCluster(), withRecords(mockRecords()))
	from := n.instance(t)
	client, err := primitivesclient.New(from).At(h.in.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	return client, from, h
}

// clocked is a network whose worker lists held's crons and lands their fires in fired.
func clocked(t *testing.T, held *listing, fired *fires) *network {
	t.Helper()
	n := newNetwork(t)
	n.working(t, held, fired)
	return n
}

func TestTheWireAnswersLikeTheSeamItReplaces(t *testing.T) {
	n := newNetwork(t)
	remote, from, h := wiredFrom(t, n)
	client := guestOf(t, remote)
	ctx := t.Context()

	audit := grantFor(auditID)
	cursor, err := client.Append(ctx, audit, "created", []byte("created"))
	require.NoError(t, err)
	require.NotEmpty(t, cursor)

	_, err = client.Append(ctx, audit, "paid", []byte("paid"))
	require.NoError(t, err)

	read, err := client.Read(ctx, audit, "", 0)
	require.NoError(t, err)
	require.Equal(t, []string{"created", "paid"}, payloads(read))

	rest, err := client.Read(ctx, audit, cursor, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"paid"}, payloads(rest))

	jobs := grantFor(jobsID)
	require.NoError(t, client.Send(ctx, jobs, "job-1", []byte("resize")))

	wire := hop{n: n, via: client, from: from.ID(), to: h.in.ID()}
	claimed := wire.claim(t, h, jobs, 10, time.Minute)
	require.Equal(t, []byte("resize"), claimed.Data)
	require.False(t, claimed.Deadline.IsZero(), "a claim with no deadline never expires")

	// THE TOKEN ROUND-TRIPS VERBATIM, which is the only thing stopping an
	// expired consumer from acknowledging work somebody else now holds.
	wire.settle(t, jobs, claimed)

	depth, err := client.Depth(ctx, jobs)
	require.NoError(t, err)
	require.EqualValues(t, 0, depth.Ready+depth.Claimed+depth.Dead)
}

func TestAWriteOffTheLeaderReachesTheCallerAsTheArmItRetries(t *testing.T) {
	client, h := wired(t)
	ctx := t.Context()

	h.cluster.stepDown()

	err := client.Send(ctx, grantFor(jobsID), "job-1", []byte("resize"))
	require.ErrorIs(t, err, wasmtier.ErrNotWritable)
	require.Contains(t, err.Error(), "does",
		"the refusal must still name whoever may write")

	_, err = client.Append(ctx, grantFor(auditID), "created", []byte("created"))
	require.ErrorIs(t, err, wasmtier.ErrNotWritable)
}

func TestAResourceThisDeploymentDoesNotDeclareIsNotFoundOverTheWireEither(t *testing.T) {
	client, _ := wired(t)
	ctx := t.Context()
	nobody := grantFor("QmNoSuchResourceIdAnywhereInThisProject00000000")

	_, err := client.Read(ctx, nobody, "", 0)
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	err = client.Send(ctx, nobody, "job-1", []byte("work"))
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
}

func TestARefusalThisCloudCannotRetryIsUnimplementedAndNotUnavailable(t *testing.T) {
	client, _ := wired(t)

	_, err := client.Append(t.Context(), grantFor(gossipID), "record", []byte("record"))
	require.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
}

func TestAnOversizedRecordIsRefusedOverTheWireWithTheTiersOwnArm(t *testing.T) {
	client, _ := wired(t)

	_, err := client.Append(t.Context(), grantFor(auditID), "large", make([]byte, MaxRecord+1))
	require.ErrorIs(t, err, wasmtier.ErrRecordTooLarge)
}

func TestAMalformedHandleNeverLeavesTheCaller(t *testing.T) {
	client, _ := wired(t)

	err := client.Send(t.Context(), invoke.Grant{Handle: "shop"}, "job-1", []byte("work"))
	require.ErrorIs(t, err, ErrNoID)
}

func TestACallBeforeTheConsensusHasFormedIsToldSoRatherThanHeld(t *testing.T) {
	in := newNetwork(t).instance(t)
	s, err := build(servicetest.As(in, Descriptor.Name),
		withConsensus(freshGroups{}),
		withRecords(mockRecords()))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })

	// Never started, so nothing has begun forming. It is the same instruction
	// as "not yet" and a different fact; both are a caller that should be
	// somewhere else.
	err = s.Local().Send(t.Context(), grantFor(jobsID), "job-1", []byte("resize"))
	require.ErrorIs(t, err, ErrForming)
}

func TestAWindowCrossesTheWireAndIsGeneratedWhereItLands(t *testing.T) {
	fired := &fires{status: 200}
	held := &listing{schedules: []Schedule{nightly("0 3 * * *")}}
	client, h := wiredOn(t, clocked(t, held, fired))

	// The clock the tasked node reads, because everything a queue decides —
	// when a claim expires, when a backoff is up — is decided against it.
	h.clock.set(at(3, 0))

	require.NoError(t, client.CronTask(t.Context(), at(2, 59), at(3, 0)))
	require.Eventually(t, func() bool { return len(fired.seen()) == 1 },
		5*time.Second, 10*time.Millisecond, "the window crossed and nothing was generated")
	require.Equal(t, []string{"2026-09-05T03:00:00Z"}, fired.seen()[0].Headers[headerFiredAt])
}

func TestAWindowHandedOverTheWireToANodeWithNoClockIsRefusedByName(t *testing.T) {
	client, _ := wired(t)

	err := client.CronTask(t.Context(), at(2, 59), at(3, 0))
	require.Error(t, err)
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	require.ErrorContains(t, err, ErrNoClock.Error())
}

func TestATaskingSaysHowFarItHasCome(t *testing.T) {
	fired := &fires{status: 200}
	held := &listing{schedules: []Schedule{nightly("0 3 * * *")}}
	client, h := wiredOn(t, clocked(t, held, fired))
	h.clock.set(at(3, 0))

	// A tasking already at the ceiling arrives at the ceiling, so the node it
	// reaches is the last one that may serve it. This one leads, so it does.
	ctx := hopsIn(t.Context(), http.Header{primitivesclient.HopHeader: []string{strconv.Itoa(maxHops - 1)}})
	require.NoError(t, client.CronTask(ctx, at(2, 59), at(3, 0)))
	require.Eventually(t, func() bool { return len(fired.seen()) == 1 },
		5*time.Second, 10*time.Millisecond)

	// AND A FOLLOWER AT THE CEILING REFUSES INSTEAD OF SENDING IT ON, which is
	// the arm the client restores from the wire status: somebody else may
	// write, so the leader retries next minute rather than reading a broken
	// cloud.
	h.cluster.stepDown()
	err := client.CronTask(ctx, at(3, 0), at(3, 1))
	require.ErrorIs(t, err, ErrNotLeading)
}

func TestARefusalOnTheWireIsTheServicesOwn(t *testing.T) {
	client, _ := wired(t)
	ctx := t.Context()
	nobody := grantFor("QmUndeclaredUndeclaredUndeclaredUndeclared00")

	// THE GUEST'S ARM, as the tier would have answered it in process.
	_, err := client.Depth(ctx, nobody)
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorIs(t, client.Settle(ctx, nobody, Delivery{ID: "1"}, true), wasmtier.ErrNotFound)
}
