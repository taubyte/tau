package database

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/services/database/model"
)

// sweeping builds a service that holds one database, in a region whose databases
// are each held by floor nodes, alone until it finds another on the network.
func sweeping(t *testing.T, holds *says, floor int) (*server, *peer.Mocknet) {
	t.Helper()
	mn := peertest.Net(t)
	reg := registered(t, mn)

	engine := &accounting{}
	registry := model.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), engine))

	s, err := databaseOn(t, mn, reg,
		withEngines(registry),
		withHoldings(holds),
		withIdle(time.Hour))
	require.NoError(t, err)
	s.region = floorOf(floor)
	t.Cleanup(func() { s.Close() })
	return s, mn
}

func sessionsSpec() model.Spec {
	return model.Spec{Type: model.KV, Project: projectID, Environment: "prod", Name: kvID}
}

func TestASweepKeepsWhatItShould(t *testing.T) {
	holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	s, _ := sweeping(t, holds, 1)

	s.reconsider(t.Context())
	require.Empty(t, holds.destroyed, "a node deleted a copy it should hold")

	at := address{project: projectID, environment: "prod", id: kvID}
	require.True(t, s.own.keeps(at.key()),
		"a node holding a database did not record keeping it, so no peer could ever leave")
}

func TestASweepHoldsOnWhenItsReplacementCannotBeReached(t *testing.T) {
	holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	// The node discovery names above this one is desired and is not this node —
	// and is not dialable either.
	s, mn := sweeping(t, holds, 1)
	gone(t, mn, s, address{project: projectID, environment: "prod", id: kvID})

	s.reconsider(t.Context())
	require.Empty(t, holds.destroyed,
		"the data was deleted although its replacement never answered")

	// And it is still held, so the next sweep tries again.
	at := address{project: projectID, environment: "prod", id: kvID}
	require.True(t, s.own.keeps(at.key()))
}

func TestASweepWalksOnlyWhatThisNodeHolds(t *testing.T) {
	holds := &says{held: true}
	s, mn := sweeping(t, holds, 1)
	gone(t, mn, s, address{project: projectID, environment: "prod", id: kvID})

	s.reconsider(t.Context())
	require.Empty(t, holds.destroyed)
}

// A node that holds nothing of its own has nothing to sweep, and its loop says so at
// once rather than ticking.
func TestASweepOfANodeHoldingNothingOfItsOwnDoesNothing(t *testing.T) {
	mn := peertest.Net(t)
	reg := registered(t, mn)
	registry := model.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))
	s, err := databaseOn(t, mn, reg, withEngines(registry), withIdle(time.Hour))
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })

	done := make(chan struct{})
	go func() { s.run(context.Background()); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("a node holding nothing of its own started sweeping anyway")
	}
}

func TestASweepCountsACoHolderItCannotConfirm(t *testing.T) {
	holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	// Two desired at a floor of two, and the other one is not dialable.
	s, mn := sweeping(t, holds, 2)
	gone(t, mn, s)

	// A DECLARATION A FAULT KEPT FROM BEING READ leaves the copy alone and uncounted.
	for range attempts(t) {
		faults := faultsOf(mn, s.node)
		seeing(t, s)
		s.reconsider(t.Context())
		require.Empty(t, holds.destroyed, "repair deleted something")
		if faults.none() {
			break
		}
	}
	require.Equal(t, 1, s.Pending(),
		"a database whose second copy could not be confirmed was counted as fine")
}

func TestASweepDoesNotReportASmallFleetAsShort(t *testing.T) {
	holds := &says{held: true, onDisk: []model.Spec{sessionsSpec()}}
	s, _ := sweeping(t, holds, 2)

	s.reconsider(t.Context())
	require.Zero(t, s.Pending())
}

func TestASweepLeavesWhatItCannotResolve(t *testing.T) {
	holds := &says{held: true, onDisk: []model.Spec{{
		Type: model.KV, Project: projectID, Environment: "prod", Name: "QmNobodyDeclaresThis",
	}}}

	s, _ := sweeping(t, holds, 1)

	s.reconsider(t.Context())
	require.Empty(t, holds.destroyed, "a copy nobody could resolve was deleted")
	require.Zero(t, s.Pending(), "it was counted as needing repair instead of being left alone")
}
