package jobs

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/pkg/queue"
	"github.com/taubyte/tau/pkg/raft"
	builderclient "github.com/taubyte/tau/services/builder/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

func TestServiceNeedsOnlyAHostAMockClusterAndItsRecords(t *testing.T) {
	s, err := newServer(aloneOn(t), Config{}, withStore(raft.NewMockCluster()), withRecords(newRecords(t)))
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

func TestNewRefusesWhatItCannotBeBuiltFrom(t *testing.T) {
	h := aloneOn(t)
	store := newStore()
	records := withRecords(newRecords(t))

	for name, tc := range map[string]func() (*server, error){
		"no host":     func() (*server, error) { return newServer(nil, Config{}, withStore(store), records) },
		"no store":    func() (*server, error) { return newServer(h, Config{}, records) },
		"a nil store": func() (*server, error) { return newServer(h, Config{}, withStore(nil)) },
		"no records": func() (*server, error) {
			return newServer(h, Config{}, withStore(store))
		},
		"a nil records": func() (*server, error) { return newServer(h, Config{}, withRecords(nil)) },
		"a lease shorter than a build": func() (*server, error) {
			return newServer(h, Config{
				BuildTimeout: time.Hour,
				Queue:        queue.Config{VisibilityTimeout: time.Minute},
			}, withStore(store), records)
		},
		"a negative tunable": func() (*server, error) {
			return newServer(h, Config{ClaimInterval: -1}, withStore(store), records)
		},
		"an apply timeout the queue refuses": func() (*server, error) {
			return newServer(h, Config{
				Queue: queue.Config{ApplyTimeout: raft.MaxApplyTimeout + time.Second},
			}, withStore(store), records)
		},
		"an option that fails": func() (*server, error) {
			return newServer(h, Config{}, func(*options) error { return errors.New("no") })
		},
		"a nil clock": func() (*server, error) { return newServer(h, Config{}, withClock(nil)) },
	} {
		t.Run(name, func(t *testing.T) {
			s, err := tc()
			require.Error(t, err)
			require.Nil(t, s)
		})
	}
}

func TestNewServerBindsNothing(t *testing.T) {
	h := newHarness(t)
	require.Nil(t, h.server.server, "no listener until it serves")

	// The protocol is free until Start takes it, which is what a second
	// listener on the same host proves.
	srv, err := rpc.Listen(t.Context(), h.host, plmclient.Protocol, http.NotFoundHandler())
	require.NoError(t, err)
	require.NoError(t, srv.Close())
}

func TestServeTwiceIsAnErrorAndSoIsServeAfterClose(t *testing.T) {
	h := newHarness(t)

	require.NoError(t, h.serve(t.Context()))
	require.ErrorContains(t, h.serve(t.Context()), "already started")

	require.NoError(t, h.Close())
	require.NoError(t, h.Close(), "Close is idempotent")
	require.ErrorContains(t, h.serve(t.Context()), "closed")
}

func TestASecondListenerOnTheProtocolIsRefused(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.serve(t.Context()))

	other, err := newServer(servicetest.As(h.in, plmclient.Descriptor.Name), Config{}, withStore(newStore()), withRecords(newRecords(t)))
	require.NoError(t, err)
	t.Cleanup(func() { other.Close() })

	require.ErrorIs(t, other.serve(t.Context()), rpc.ErrProtocolTaken)
}

func TestCloseStopsTheClaimLoop(t *testing.T) {
	h := newHarnessCfg(t, func(c *Config) {
		c.ClaimInterval = time.Millisecond
		c.ReconcileEvery = time.Millisecond
	})

	require.NoError(t, h.serve(t.Context()))
	require.NoError(t, h.Close())

	select {
	case <-h.stopped:
	default:
		t.Fatal("Close returned with the loop still running")
	}
}

func TestCloseLeavesTheStoreAlone(t *testing.T) {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	require.NoError(t, h.Close())

	require.NotEmpty(t, h.records.keys(t, eventPrefix(id)))
}

func TestTheQueueAndItsDeadLetterAreNamedFromTheDomain(t *testing.T) {
	h := newHarness(t)
	require.Equal(t, plmclient.QueueDomain, h.cfg.Queue.Name)
	require.Equal(t, "plm/queue/dead", h.cfg.Queue.DeadLetter)
	require.NotNil(t, h.dead)
}

func TestServerOptionsReachTheListener(t *testing.T) {
	var configured bool
	h := newHarness(t, withServerOptions(rpc.WithHTTPServer(func(*http.Server) {
		configured = true
	})))

	require.NoError(t, h.serve(t.Context()))
	require.True(t, configured, "a ServerOption given to New must reach rpc.Listen")
}

// A run the network lost before it began is abandoned all the same, and is run
// again until one is in flight when the node closes.
func TestCloseAbandonsTheRunInFlightRatherThanFailingTheJob(t *testing.T) {
	intact(t, closeAbandonsTheRunInFlightRatherThanFailingTheJob)
}

func closeAbandonsTheRunInFlightRatherThanFailingTheJob(t *testing.T) bool {
	h := newHarnessCfg(t, func(c *Config) {
		c.ClaimInterval = time.Millisecond
	})
	id := h.planned(t, testRef, testCommit)
	faults := h.net.faulted()

	started := make(chan struct{}, 1)
	h.builder.run = func(ctx context.Context, _ builderclient.Work, _ builderclient.Output) error {
		started <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	}

	require.NoError(t, h.serve(t.Context()))
	inFlight := false
	require.Eventually(t, func() bool {
		select {
		case <-started:
			inFlight = true
			return true
		default:
		}
		rec, found, err := h.readRecord(id)
		return err == nil && found && rec.status() == plmv1.JobStatus_JobStatusClaimed && faults != h.net.faulted()
	}, 5*time.Second, time.Millisecond, "the claim loop never ran the job")
	require.NoError(t, h.Close())

	rec := h.mustRecord(t, id)
	require.Equal(t, plmv1.JobStatus_JobStatusClaimed, rec.status(),
		"a shutdown must not write a terminal status for a build nothing finished")
	require.Empty(t, rec.Reason)

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 1, claimed, "an abandoned delivery is left for its claim to expire")

	// And the claim expires, and the queue hands the job to the next claimer.
	h.clock.advance(h.cfg.Queue.VisibilityTimeout + time.Second)
	d, err := h.work.Claim()
	require.NoError(t, err)
	require.Equal(t, id, d.ID)
	require.Equal(t, uint32(2), d.Attempt, "the interrupted delivery cost an attempt")
	return inFlight
}

// A RUN WHOSE ANSWER IS IN HAND WHEN THE NODE SHUTS DOWN IS STILL SETTLED. A builder
// is reached over the network, so a call made once the loop's context is cancelled
// never reads an answer; what can land on the way out is the shutdown arriving after
// the answer, while the job is settled. The builder arms it: the loop's context is
// cancelled at the next write to the job records, which is the settle's first.
func TestARunThatFinishedDuringAShutdownIsStillSettled(t *testing.T) {
	intact(t, aRunThatFinishedDuringAShutdownIsStillSettled)
}

func aRunThatFinishedDuringAShutdownIsStillSettled(t *testing.T) bool {
	h := newHarness(t)
	id := h.planned(t, testRef, testCommit)

	ctx, cancel := context.WithCancelCause(t.Context())
	var shutdown atomic.Bool
	h.builder.run = func(context.Context, builderclient.Work, builderclient.Output) error {
		h.records.onBatch(func() {
			shutdown.Store(true)
			cancel(errShuttingDown)
		})
		return nil
	}

	var worked bool
	carried := h.carried(func() {
		var err error
		worked, err = h.step(ctx)
		require.NoError(t, err)
	})
	require.True(t, worked)
	if !carried && !shutdown.Load() {
		require.Equal(t, plmv1.JobStatus_JobStatusClaimed, h.status(t, id), "a run lost to its builder leaves its job claimed")
		return false
	}
	require.True(t, shutdown.Load(), "the shutdown never landed")
	require.ErrorIs(t, context.Cause(ctx), errShuttingDown)

	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, h.status(t, id), "settled although the answer was read before the shutdown landed")
	require.Equal(t, testCommit, h.lastCommit(testProject, testRepo, testRef, testEnvironment))

	ready, claimed := depthOf(t, h.work)
	require.Equal(t, 0, ready)
	require.Equal(t, 0, claimed, "a finished run is acknowledged even on the way out")
	return true
}
