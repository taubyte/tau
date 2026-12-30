package database

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	libp2ptest "github.com/libp2p/go-libp2p/core/test"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	cm "github.com/taubyte/tau/services/cm/client"
	kvengine "github.com/taubyte/tau/services/database/engines/kv"
	"github.com/taubyte/tau/services/database/model"
)

// Who answers for a raft database: real routing over real services, with an engine
// refusing the way a follower's store does.

// ledgers is n database services on one network, each with its own engine, all
// reading the same deployment and all able to keep raft, each alone until its
// discovery finds the others.
func ledgers(t *testing.T, n int) ([]*server, []*accounting) {
	services, engines, _ := ledgersAt(t, n, cm.Defaults().Replication)
	return services, engines
}

// ledgersAt is ledgers in a region whose databases are each held by floor nodes,
// on the network they share.
func ledgersAt(t *testing.T, n, floor int) ([]*server, []*accounting, *peer.Mocknet) {
	t.Helper()
	mn := peertest.Net(t)
	reg := registered(t, mn)

	services := make([]*server, 0, n)
	engines := make([]*accounting, 0, n)
	for range n {
		engine := &accounting{}
		registry := model.NewRegistry()
		require.NoError(t, registry.Register(t.Context(), engine))
		engine.forgetProbe()

		s := serveOn(t, mn, reg, floor,
			withEngines(registry),
			withConsensus(model.CRDT, model.Raft),
			withIdle(time.Hour))
		services = append(services, s)
		engines = append(engines, engine)
	}
	require.NoError(t, mn.LinkAll())
	return services, engines, mn
}

// engineOf is the engine of s among services.
func engineOf(services []*server, engines []*accounting, s *server) *accounting {
	return engines[slices.Index(services, s)]
}

// ledgerGrant names the raft database the fixture declares, and ledgerAt is the
// same database as an address — the SAME project, which is what makes a write
// through one and a read through the other be about one store.
func ledgerGrant() invoke.Grant {
	return invoke.Grant{Handle: projectID + "/prod/" + raftID}
}

func ledgerAt() address {
	return address{project: projectID, environment: "prod", id: raftID}
}

func TestALedgerIsAnsweredByTheNodeThatLeadsItsGroup(t *testing.T) {
	services, engines := ledgers(t, 2)
	follower, leader := services[0], services[1]

	// The first node's store is a follower's: it refuses and names who leads.
	engines[0].refusing(NotLeading{Leader: leader.peer})

	kvs, err := localOf(t, follower).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	require.NoError(t, kvs.Put(t.Context(), "entry-1", []byte("one")))

	// AND IT LANDED ON THE LEADER, which is the assertion: a write accepted by
	// the node that was asked would be an entry nothing ordered.
	there, err := localOf(t, leader).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	value, err := there.Get(t.Context(), "entry-1")
	require.NoError(t, err)
	require.Equal(t, []byte("one"), value)

	// The read takes the same route, so a caller reads what it just wrote
	// through the node it wrote through.
	back, err := kvs.Get(t.Context(), "entry-1")
	require.NoError(t, err)
	require.Equal(t, []byte("one"), back)

	keys, err := kvs.Keys(t.Context(), "entry")
	require.NoError(t, err)
	require.Equal(t, []string{"entry-1"}, keys)

	require.NoError(t, kvs.Delete(t.Context(), "entry-1"))
	_, err = kvs.Get(t.Context(), "entry-1")
	require.Error(t, err, "the delete was answered by a node that then had nothing to delete")
}

func TestACallAlreadyForwardedTwiceIsRefusedRatherThanSentOnAgain(t *testing.T) {
	services, engines, mn := ledgersAt(t, 3, cm.Defaults().Replication)

	// Every node points at the next, and the last points back at the first.
	for i := range services {
		engines[i].refusing(NotLeading{Leader: services[(i+1)%len(services)].peer})
	}

	kvs, err := services[0].Local().OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	for range attempts(t) {
		faults := faultsOf(mn, nodesOf(services...)...)
		seeingAlone(t, services...)
		err = kvs.Put(t.Context(), "entry-1", []byte("one"))
		require.Error(t, err, "a cycle of nodes each naming the next answered a write")
		if faults.none() {
			require.ErrorContains(t, err, "already come",
				"the call was stopped by something other than the hop count")
			return
		}
		// A HOP A FAULT DROPPED ENDS THE CALL SOONER, as a retry.
		require.True(t, beside{}.sendsAgain(err), "%v", err)
	}
}

func TestANodePlacementDidNotChooseNeverOpensTheGroup(t *testing.T) {
	untilIntact(t, func(t *testing.T) bool {
		// One node holds each database, and each finds the other: the one ranked
		// second is not chosen.
		services, engines, mn := ledgersAt(t, 2, 1)
		finds(t, mn, services)
		ranked := byRank(ledgerAt(), services)
		chosen, outsider := ranked[0], ranked[1]

		faults := faultsOf(mn, nodesOf(services...)...)
		seeing(t, services...)
		kvs, err := outsider.Local().OpenKV(t.Context(), ledgerGrant())
		require.NoError(t, err)
		err = kvs.Put(t.Context(), "entry-1", []byte("one"))
		opened, _ := engineOf(services, engines, outsider).counts()
		if !faults.none() {
			// A FAULT CAN HIDE THE CHOSEN NODE from the outsider, which then holds the
			// database as the placement it saw says. The call is answered or a retry.
			require.True(t, err == nil || beside{}.sendsAgain(err), "%v", err)
			return false
		}
		require.NoError(t, err)
		require.Zero(t, opened, "the node placement did not choose became a voter by being asked")

		there, err := localOf(t, chosen).OpenKV(t.Context(), ledgerGrant())
		require.NoError(t, err)
		value, err := there.Get(t.Context(), "entry-1")
		require.NoError(t, err)
		require.Equal(t, []byte("one"), value)
		return true
	})
}

func TestANodeThatCanNameNobodyRefusesRatherThanOpening(t *testing.T) {
	services, engines, mn := ledgersAt(t, 1, 1)
	alone := services[0]

	// Discovery still names a node that outranks this one and has gone, which is
	// what a view of the peers mid-change looks like.
	gone(t, mn, alone, ledgerAt())

	kvs, err := alone.Local().OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	for range attempts(t) {
		faults := faultsOf(mn, alone.node)
		seeingAlone(t, alone)
		err = kvs.Put(t.Context(), "entry-1", []byte("one"))
		if faults.none() {
			require.ErrorIs(t, err, ErrNotHere)
			break
		}
		require.True(t, beside{}.sendsAgain(err), "%v", err)
	}

	opened, _ := engines[0].counts()
	require.Zero(t, opened)
}

func TestAGroupThatHasNotFormedIsARetryAndNeverAMiss(t *testing.T) {
	services, engines, mn := ledgersAt(t, 1, cm.Defaults().Replication)
	engines[0].refusing(ErrGroupForming)

	kvs, err := services[0].Local().OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	for range attempts(t) {
		faults := faultsOf(mn, services[0].node)
		seeingAlone(t, services[0])
		_, err = kvs.Get(t.Context(), "entry-1")
		if faults.none() {
			break
		}
		require.True(t, beside{}.sendsAgain(err), "a group that has not formed answered %v", err)
	}
	require.ErrorIs(t, err, ErrGroupForming)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(err)),
		"a group that has not formed is not something to give up on")

	for _, err := range []error{
		ErrGroupForming,
		NotLeading{},
		NotLeading{Leader: "12D3KooWsomebody"},
		ErrNotHere,
	} {
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(err)), "%v", err)
	}

	// AND NotLeading IS ErrNotLeading WHEREVER IT IS CAUGHT, so a caller that
	// asks by sentinel and one that reads the leader off it agree.
	require.ErrorIs(t, NotLeading{Leader: "x"}, ErrNotLeading)
	require.Contains(t, NotLeading{Leader: "x"}.Error(), "x")
	require.Contains(t, NotLeading{}.Error(), "no node leads it yet")
}

func TestARefusalSurvivesBeingForwardedBack(t *testing.T) {
	for _, err := range []error{
		ErrNoKey,
		ErrWrongModel,
		ErrModelUnserved,
		ErrConsensusUnserved,
		ErrNotDeclared,
		ErrNotSet,
		kvengine.ErrNotFound,
		ErrTooManyResident,
		ErrReleasing,
		ErrGroupForming,
		ErrNotHere,
		ErrUnreachable,
		ErrGroupClosed,
		errors.New("the disk is on fire"),
	} {
		sent := wire(err)
		back := refusal(sent)
		require.Equal(t, connect.CodeOf(sent), connect.CodeOf(wire(back)),
			"%v came back as a different instruction than it went out as", err)
		require.ErrorContains(t, back, err.Error(),
			"the answering node's own sentence did not travel with the code")
	}

	require.NoError(t, refusal(nil))
}

func TestAnUnnamedConsensusIsRefusedAtConstruction(t *testing.T) {
	mn := peertest.Net(t)
	registry := model.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	_, err := databaseOn(t, mn, nil,
		withEngines(registry),
		withConsensus(model.CRDT, ""))
	require.ErrorContains(t, err, "unnamed consensus")
}

func TestANodeAnswersALedgerAsAVoterAndNotAsBytesOnDisk(t *testing.T) {
	untilIntact(t, func(t *testing.T) bool {
		services, engines, mn := ledgersAt(t, 2, 1)
		ranked := byRank(ledgerAt(), services)
		asked, elsewhere := ranked[0], ranked[1]

		at := ledgerAt()
		declaration, err := again(t, beside{}, func() (declared, error) { return asked.declared(t.Context(), at) })
		require.NoError(t, err)

		// A node that has found nobody else is every holder there is, so it votes.
		holding := asked.voting(t.Context(), at, declaration)
		require.True(t, holding.GetHeld())
		require.True(t, holding.GetKeeps())

		opened, _ := engineOf(services, engines, asked).counts()
		require.Equal(t, 1, opened, "answering as a voter did not open the group")

		// And a node placement did not choose answers no without opening: it finds the
		// one ranked above it.
		finds(t, mn, services)
		faults := faultsOf(mn, nodesOf(services...)...)
		seeing(t, services...)
		holding = elsewhere.voting(t.Context(), at, declaration)
		opened, _ = engineOf(services, engines, elsewhere).counts()
		twice, _ := engineOf(services, engines, asked).counts()
		require.Equal(t, 1, twice, "one voter opened its group twice")
		if !faults.none() {
			// A FAULT CAN HIDE THE NODE RANKED ABOVE, and then this one is every holder
			// it can see.
			return false
		}
		require.False(t, holding.GetHeld())
		require.Zero(t, opened, "a node that should not vote opened the group anyway")
		return true
	})
}

func TestANodeWhoseGroupHasNoLeaderAsksTheOtherVoters(t *testing.T) {
	services, engines, mn := ledgersAt(t, 2, cm.Defaults().Replication)
	asking := services[0]
	finds(t, mn, services)

	// This node's own group has not formed, which is what a node that has just
	// opened one looks like for as long as raft looks for peers.
	engines[0].refusing(ErrGroupForming)

	kvs, err := asking.Local().OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	for range attempts(t) {
		faults := faultsOf(mn, nodesOf(services...)...)
		seeing(t, services...)
		err := kvs.Put(t.Context(), "entry-1", []byte("one"))
		require.Error(t, err, "a write into a group with no leader was accepted")
		asked(t, asking, ledgerAt())
		opened, _ := engines[1].counts()
		if faults.none() {
			require.ErrorIs(t, err, ErrGroupForming)
			require.Equal(t, 1, opened, "the other voter was never asked, so its group would never form")
			return
		}
		// A FAULT CAN LOSE THE ASK, and the caller sends its retry again, which asks again.
		require.True(t, beside{}.sendsAgain(err), "%v", err)
	}
}

// asked waits until s has no round of asking about at's group in flight. Nothing but
// the test's own step starts one: the nodes of ledgersAt hold nothing to sweep.
func asked(t *testing.T, s *server, at address) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.warmMu.Lock()
		defer s.warmMu.Unlock()
		return !s.warming[at.key()]
	}, 15*time.Second, 5*time.Millisecond, "a round of asking never ended")
}

func TestOneRoundOfAskingAtATime(t *testing.T) {
	services, _ := ledgers(t, 1)
	s := services[0]
	at := ledgerAt()

	// Nothing to ask is not a round at all.
	s.warm(t.Context(), at, nil)
	require.Empty(t, s.warming)

	// A round already in flight is not started again: a group forms in tens of
	// seconds and every request in that window would otherwise start its own.
	s.warmMu.Lock()
	s.warming = map[string]bool{at.key(): true}
	s.warmMu.Unlock()

	s.warm(t.Context(), at, []string{"12D3KooWnobody"})

	s.warmMu.Lock()
	still := s.warming[at.key()]
	s.warmMu.Unlock()
	require.True(t, still, "a second round was started over the first")
}

func TestARouteToNowhereRefusesRatherThanAnswering(t *testing.T) {
	services, _ := ledgers(t, 1)
	nowhere := &routed{service: services[0], at: ledgerAt()}

	require.ErrorIs(t, nowhere.Put(t.Context(), "k", []byte("v")), ErrNotHere)
	require.ErrorIs(t, nowhere.Delete(t.Context(), "k"), ErrNotHere)

	_, err := nowhere.Get(t.Context(), "k")
	require.ErrorIs(t, err, ErrNotHere)
	_, err = nowhere.List(t.Context(), "")
	require.ErrorIs(t, err, ErrNotHere)
	_, err = nowhere.Watch(t.Context(), "")
	require.ErrorIs(t, err, ErrNotHere)

	// AND CLOSING IT RELEASES NOTHING: the resident table owns what it routes
	// to, and closing here would close a database another caller is holding.
	require.NoError(t, nowhere.Close())
}

func TestAVoterThatHasGoneDoesNotTakeTheLedgerWithIt(t *testing.T) {
	services, _ := ledgers(t, 2)
	outsider, chosen := services[0], services[1]

	gone, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	at := ledgerAt()
	through := &routed{
		service: outsider, at: at,
		others: []string{gone.String(), chosen.peer},
	}

	require.NoError(t, sent(t, beside{}, func() error { return through.Put(t.Context(), "entry-1", []byte("one")) }))

	there, err := localOf(t, chosen).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	value, err := there.Get(t.Context(), "entry-1")
	require.NoError(t, err)
	require.Equal(t, []byte("one"), value)

}

func TestAVoterThatAnswersEndsTheWalk(t *testing.T) {
	services, engines, mn := ledgersAt(t, 3, cm.Defaults().Replication)
	outsider, refuses, would := services[0], services[1], services[2]

	// The first voter answers, and what it answers is a refusal.
	engines[1].refusing(NotLeading{})

	through := &routed{
		service: outsider, at: ledgerAt(),
		others: []string{refuses.peer, would.peer},
	}
	there, err := would.Local().OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	for run := range attempts(t) {
		entry := fmt.Sprintf("entry-%d", run)
		faults := faultsOf(mn, nodesOf(services...)...)
		seeingAlone(t, services...)
		err := through.Put(t.Context(), entry, []byte("one"))
		_, seen := there.Get(t.Context(), entry)
		if !faults.none() {
			// A VOTER A FAULT KEPT THE CALL FROM IS WALKED PAST, and the next may answer.
			require.True(t, err == nil || beside{}.sendsAgain(err), "%v", err)
			continue
		}

		// The code and the answering node's sentence survive the round trip.
		require.ErrorContains(t, err, ErrNotLeading.Error())
		require.NotErrorIs(t, err, ErrNotHere,
			"a voter's own refusal was read as a node that could not be reached")

		// AND THE NEXT VOTER NEVER SAW THE CALL.
		require.Error(t, seen, "the walk went past a refusal and wrote through the next voter")
		return
	}
}

func TestAHopCountThisNodeCannotReadIsTheCeiling(t *testing.T) {
	type testCase struct {
		header string
		want   int
	}
	for _, tc := range []testCase{
		{"", 0},
		{"1", 1},
		{"banana", maxHops},
		{"-3", maxHops},
	} {
		header := http.Header{}
		if tc.header != "" {
			header.Set(hopHeader, tc.header)
		}
		require.Equal(t, tc.want, hopsOf(hopsIn(t.Context(), header)), "%q", tc.header)
	}
}

func TestALedgerThatCannotBeOpenedIsNotHeld(t *testing.T) {
	services, engines := ledgers(t, 1)
	s := services[0]
	engines[0].refuse = errors.New("no disk")

	at := ledgerAt()
	declaration, err := again(t, beside{}, func() (declared, error) { return s.declared(t.Context(), at) })
	require.NoError(t, err)

	require.False(t, s.voting(t.Context(), at, declaration).GetHeld())

	_, err = s.route(t.Context(), at, declaration)
	require.ErrorContains(t, err, "no disk")
}

func TestAGroupThisNodeOpenedIsStillAnsweredWhenPlacementMovesOn(t *testing.T) {
	services, engines, mn := ledgersAt(t, 2, 1)
	ranked := byRank(ledgerAt(), services)
	elsewhere, leads := ranked[0], ranked[1]

	// Placement chose this node, so it opened the group and it leads it.
	kvs, err := localOf(t, leads).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	require.NoError(t, kvs.Put(t.Context(), "entry-1", []byte("one")))

	opened, _ := engineOf(services, engines, leads).counts()
	require.Equal(t, 1, opened, "the node placement chose never opened the group")

	// AND THEN PLACEMENT NAMES SOMEBODY ELSE: discovery finds a node ranked above.
	finds(t, mn, services)

	still, err := localOf(t, leads).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)

	value, err := still.Get(t.Context(), "entry-1")
	require.NoError(t, err, "the node leading the group refused the group it leads")
	require.Equal(t, []byte("one"), value)

	require.NoError(t, still.Put(t.Context(), "entry-2", []byte("two")))

	// AND IT SAYS SO WHEN ASKED, because a voter that told its peers it holds
	// nothing is a voter the rest of the fleet cannot count.
	declaration, err := again(t, beside{}, func() (declared, error) { return leads.declared(t.Context(), ledgerAt()) })
	require.NoError(t, err)
	require.True(t, leads.voting(t.Context(), ledgerAt(), declaration).GetHeld())

	// AND NOTHING WAS SENT ANYWHERE: the other node is not in this group.
	there, err := localOf(t, elsewhere).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	_, err = there.Get(t.Context(), "entry-2")
	require.Error(t, err, "a node that leads a group forwarded a call it could answer")
}

func TestTheSweepKeepsAskingTheOtherVotersAboutALedger(t *testing.T) {
	services, engines, mn := ledgersAt(t, 2, cm.Defaults().Replication)
	opened := services[0]
	finds(t, mn, services)

	// THE REQUEST PATH SUCCEEDS, which is the condition under test: a group
	// with a leader never asks anybody anything.
	kvs, err := localOf(t, opened).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	require.NoError(t, kvs.Put(t.Context(), "entry-1", []byte("one")))

	other, _ := engines[1].counts()
	require.Zero(t, other, "the other voter was asked by the request path, so the sweep proves nothing")

	for range attempts(t) {
		faults := faultsOf(mn, nodesOf(services...)...)
		seeing(t, services...)
		opened.reconsiderLedgers(t.Context())
		asked(t, opened, ledgerAt())
		if faults.none() {
			other, _ = engines[1].counts()
			require.Equal(t, 1, other,
				"nothing ever re-checked, so this ledger is a cluster of one for the life of the process")
			return
		}
		// A FAULT CAN LOSE THE ASK, and the next sweep asks again.
	}
}

func TestAnAnswerAndASilenceAreNotTheSameUnavailable(t *testing.T) {
	// Anything this service wrote carries the mark and keeps its own sentinel.
	require.ErrorIs(t, refusal(wire(ErrNotLeading)), ErrNotLeading)
	require.NotErrorIs(t, refusal(wire(ErrNotLeading)), ErrUnreachable)

	// A NODE THE CALL NEVER REACHED IS A SILENCE, and so is an answer without the
	// mark. A silence is walked past.
	services, _, mn := ledgersAt(t, 1, cm.Defaults().Replication)
	other, err := dialRemote(services[0].host, gone(t, mn, services[0]))
	require.NoError(t, err)
	t.Cleanup(func() { other.Close() })

	for _, back := range []error{
		other.kv(ledgerAt(), 0).Put(t.Context(), "entry-1", []byte("one")),
		refusal(errors.New("dial backoff")),
		refusal(connect.NewWireError(connect.CodeUnavailable, errors.New("stream reset"))),
	} {
		require.ErrorIs(t, back, ErrUnreachable, "%v", back)
		require.ErrorIs(t, back, ErrNotHere,
			"a node that did not answer stopped a walk that should have gone on")
	}

	// AND A CALL THAT WENT AND LOST ITS ANSWER IS NEITHER: the node may have run it,
	// so it goes back to the caller as a retry and is not sent on.
	lost := refusal(connect.NewError(connect.CodeUnavailable, errors.New("stream reset")))
	require.NotErrorIs(t, lost, ErrNotHere, "a call that may have run was sent on")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(lost)))
}

// countsPuts is a voter's engine counting the writes it takes.
type countsPuts struct{ puts atomic.Int32 }

func (c *countsPuts) put() { c.puts.Add(1) }

// dropsItsCaller is a voter that takes a write and loses its answer: its node drops
// the connection to the caller before it answers.
type dropsItsCaller struct {
	countsPuts
	node   peer.Node
	caller libp2ppeer.ID
}

func (d *dropsItsCaller) put() {
	d.countsPuts.put()
	d.node.Host().Network().ClosePeer(d.caller)
}

// A FORWARD THAT REACHED A VOTER AND LOST ITS ANSWER MAY HAVE BEEN APPLIED, so the
// walk ends there: the caller hears a retry, and the write went through one voter.
func TestAForwardThatLostItsAnswerIsNotSentOnToTheNextVoter(t *testing.T) {
	services, engines, mn := ledgersAt(t, 3, cm.Defaults().Replication)
	outsider, drops, next := services[0], services[1], services[2]

	dropping := &dropsItsCaller{node: drops.node, caller: outsider.node.ID()}
	counting := &countsPuts{}
	engines[1].watch(dropping)
	engines[2].watch(counting)

	through := &routed{
		service: outsider, at: ledgerAt(),
		others: []string{drops.peer, next.peer},
	}

	for run := range attempts(t) {
		faults := faultsOf(mn, nodesOf(services...)...)
		seeingAlone(t, services...)
		first, second := dropping.puts.Load(), counting.puts.Load()
		err := through.Put(t.Context(), fmt.Sprintf("entry-%d", run), []byte("one"))
		first, second = dropping.puts.Load()-first, counting.puts.Load()-second
		require.LessOrEqual(t, first+second, int32(1), "one forward was applied on two voters")
		if !faults.none() {
			// A FIRST VOTER A FAULT KEPT THE CALL FROM is a silence, and the next answers.
			require.True(t, err == nil || beside{}.sendsAgain(err), "%v", err)
			continue
		}
		require.Error(t, err, "an answer the voter's node dropped arrived")
		require.NotErrorIs(t, err, ErrNotHere, "a forward that may have run was sent on")
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(err)), "%v", err)
		require.Equal(t, int32(1), first, "the first voter never took the write")
		require.Zero(t, second, "the next voter took a write the first may have applied")
		return
	}
}

func TestANodeThatHasClosedItsGroupsSendsTheCallOn(t *testing.T) {
	services, engines, mn := ledgersAt(t, 2, cm.Defaults().Replication)
	leaving, other := services[0], services[1]
	finds(t, mn, services)

	engines[0].refusing(ErrGroupClosed)

	kvs, err := localOf(t, leaving).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	require.NoError(t, kvs.Put(t.Context(), "entry-1", []byte("one")),
		"a node whose group is gone refused a call another voter could answer")

	there, err := localOf(t, other).OpenKV(t.Context(), ledgerGrant())
	require.NoError(t, err)
	value, err := there.Get(t.Context(), "entry-1")
	require.NoError(t, err)
	require.Equal(t, []byte("one"), value)
}

func TestTheSweepDoesNotLeaveALedgerItCannotResolve(t *testing.T) {
	services, _ := ledgers(t, 1)
	s := services[0]

	s.opening(address{project: "nobody", environment: "prod", id: "QmNeverDeclared"})
	s.reconsiderLedgers(t.Context())
	require.Len(t, s.ledgers(), 1, "a ledger nobody could resolve was forgotten")

	// AND A SWEEP THAT HAS BEEN STOPPED STOPS.
	stopped, done := context.WithCancel(t.Context())
	done()
	s.reconsiderLedgers(stopped)
}
