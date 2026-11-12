package raft

import (
	"path"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

// offering answers Offer from what it was given, and holds a peer it was told to
// until the test ends: one that never answers.
type offering struct {
	internalClient
	offers  map[peer.ID]offer
	silent  map[peer.ID]bool
	release chan struct{}

	mu    sync.Mutex
	asked []peer.ID
}

func (o *offering) askedSoFar() []peer.ID {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.asked)
}

func (o *offering) Offer(target peer.ID) (offer, error) {
	o.mu.Lock()
	o.asked = append(o.asked, target)
	o.mu.Unlock()
	if o.silent[target] {
		<-o.release
	}
	answer, ok := o.offers[target]
	if !ok {
		return offer{}, ErrNoLeader
	}
	return answer, nil
}

func formationMember(t *testing.T, node taupeer.Node, namespace string, client internalClient) (*cluster, *member) {
	t.Helper()
	c := &cluster{Node: node, namespace: namespace}
	return c, &member{raft: onEngine(t, node, namespace, quickTimeouts), raftClient: client}
}

func TestAMemberPrefersTheFormationThatNamesIt(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	c := &cluster{Node: node}
	other := strangerID(t)
	low, high := make([]byte, formationSize), make([]byte, formationSize)
	high[0] = 1
	namesMe := offer{formation: high, members: []peer.ID{other, node.ID()}}
	led := offer{formation: low, leader: other}
	lowest := offer{formation: low}
	higher := offer{formation: high}

	require.True(t, c.prefers(namesMe, led))
	require.False(t, c.prefers(led, namesMe))
	require.True(t, c.prefers(led, lowest))
	require.True(t, c.prefers(lowest, higher))
	require.False(t, c.prefers(higher, lowest))
}

// A MEMBER BOUND TO NO FORMATION BINDS TO ONE ITS PEERS OFFER, picking the same
// one every node would, and waits for no peer that does not answer.
func TestAMemberBindsToAFormationItsPeersOffer(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	named, quiet, unbound, gone, orphaned := strangerID(t), strangerID(t), strangerID(t), strangerID(t), strangerID(t)
	theirs := newFormation()
	client := &offering{
		offers: map[peer.ID]offer{
			named:    {formation: theirs, members: []peer.ID{named, node.ID()}},
			unbound:  {},
			orphaned: {formation: newFormation()},
		},
		silent:  map[peer.ID]bool{quiet: true},
		release: make(chan struct{}),
	}
	t.Cleanup(func() { close(client.release) })
	c, m := formationMember(t, node, "binds", client)

	require.False(t, wasBound(c.bindVia(m, []peer.ID{node.ID(), unbound, gone})), "bound with no formation offered")
	require.False(t, wasBound(c.bindVia(m, []peer.ID{orphaned})), "bound to a formation that neither names it nor has a leader")
	require.Nil(t, m.raft.Formation())
	require.NotContains(t, client.askedSoFar(), node.ID(), "it asked itself")

	began := time.Now()
	require.True(t, wasBound(c.bindVia(m, []peer.ID{quiet, unbound, named})))
	require.Less(t, time.Since(began), offerWait+time.Second, "it waited past its time for a peer that never answers")
	require.Equal(t, theirs, m.raft.Formation())

	asked := len(client.askedSoFar())
	require.True(t, wasBound(c.bindVia(m, []peer.ID{named})))
	require.Len(t, client.askedSoFar(), asked, "a bound member asked for offers")
}

// A BINDING THE STORE REFUSES IS NO BINDING: the group stays bound to none, and a
// bootstrap whose formation cannot be written writes nothing.
func TestABindingTheStoreRefusesIsNone(t *testing.T) {
	mn := peertest.Net(t)
	const namespace = "bind-refused"
	store := newFaultStore()
	store.failPut(path.Join(RaftStoragePrefix, namespace, "engine", "formation"), errNoSpace)
	node := storeNode{Node: newMockNode(t, mn), store: store}
	theirs := newFormation()
	c, m := formationMember(t, node, namespace, &offering{offers: map[peer.ID]offer{node.ID(): {}}})
	g := m.raft

	require.ErrorIs(t, g.Bind(theirs, standing{}), errNoSpace)
	require.Nil(t, g.Formation())
	require.ErrorIs(t, g.Bootstrap([]peer.ID{node.ID()}), errNoSpace)
	require.Nil(t, g.Formation())
	require.True(t, g.Pristine(), "a bootstrap whose formation was refused wrote entries")

	other := strangerID(t)
	m.raftClient = &offering{offers: map[peer.ID]offer{other: {formation: theirs, members: []peer.ID{node.ID()}}}}
	require.False(t, wasBound(c.bindVia(m, []peer.ID{other})), "a refused binding counted as bound")
}

// A GROUP WHOSE ENGINE HAS STOPPED binds to nothing and holds nothing it can say.
func TestAGroupOnAStoppedEngineBindsToNothing(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	e := engineFor(node)
	fsm := newKVFSM(t.Context(), node.Store(), path.Join(RaftStoragePrefix, "stopped"), nil)
	g, err := e.open("stopped", groupConfig{timeouts: quickTimeouts, machine: fsm, store: node.Store()})
	require.NoError(t, err)
	require.NoError(t, g.Close())
	e.release()

	require.ErrorIs(t, g.Bind(newFormation(), standing{}), ErrShutdown)
	require.False(t, g.Pristine())
}

func TestAPeerIsExchangedWithOnceAtATime(t *testing.T) {
	self, other := strangerID(t), strangerID(t)
	pt := newPeerTracker(self)
	require.True(t, pt.startExchange(other))
	require.False(t, pt.startExchange(other), "a second exchange started while one was under way")
	pt.endExchange(other, false)
	require.True(t, pt.startExchange(other))
	pt.endExchange(other, true)
	require.False(t, pt.startExchange(other), "a peer whose exchange failed was asked again at once")
	pt.mu.Lock()
	pt.failedExchange[other] = probeWait{next: time.Now().Add(-time.Millisecond), wait: probeFirstWait}
	pt.mu.Unlock()
	require.True(t, pt.startExchange(other), "a peer whose exchange failed was never asked again")
	pt.endExchange(other, false)
	require.NotContains(t, pt.failedExchange, other, "a peer that answered stayed backed off")
}

func TestAnOfferFromAPeerOutsideTheGroupFails(t *testing.T) {
	mn := peertest.Net(t)
	_, cli := callerOf(t, mn, "offer-outside", sameStore)
	outside := newMockNode(t, mn)
	require.NoError(t, mn.LinkAll())
	_, err := cli.Offer(outside.ID())
	require.Error(t, err)
}

// A PEER WHOSE PROBE FOUND NOTHING IS PROBED AGAIN, ever less often: what failed
// may have been the moment and not the peer.
func TestAPeerIsProbedAgainLessOften(t *testing.T) {
	self, other := strangerID(t), strangerID(t)
	pt := newPeerTracker(self)
	require.True(t, pt.probeDue(other))
	require.False(t, pt.probeDue(other), "probed again before its wait")

	waits := []time.Duration{2 * probeFirstWait, 4 * probeFirstWait}
	for _, want := range waits {
		pt.mu.Lock()
		last := pt.probed[other]
		last.next = time.Now().Add(-time.Millisecond)
		pt.probed[other] = last
		pt.mu.Unlock()
		require.True(t, pt.probeDue(other), "never probed again")
		require.Equal(t, want, pt.probed[other].wait)
	}

	pt.mu.Lock()
	pt.probed[other] = probeWait{next: time.Now().Add(-time.Millisecond), wait: probeMaxWait}
	pt.mu.Unlock()
	require.True(t, pt.probeDue(other))
	require.Equal(t, probeMaxWait, pt.probed[other].wait, "the wait grew past its ceiling")

	pt.heardFrom(other)
	require.True(t, pt.probeDue(other), "a peer heard from directly stayed backed off")
	require.Equal(t, probeFirstWait, pt.probed[other].wait)
}

// A CANDIDATE NOBODY REACHES IS DROPPED in time, and one reached lately is kept.
func TestACandidateNobodyReachesIsDropped(t *testing.T) {
	self, gone, kept, heardOf := strangerID(t), strangerID(t), strangerID(t), strangerID(t)
	pt := newPeerTracker(self)
	pt.addPeer(gone)
	pt.addPeer(heardOf)
	pt.heardFrom(kept)

	pt.mu.Lock()
	pt.startTime = pt.startTime.Add(-2 * candidateTTL)
	pt.heard[gone] = time.Now().Add(-2 * candidateTTL)
	pt.mu.Unlock()
	pt.prune()

	require.ElementsMatch(t, []peer.ID{kept}, pt.allPeers())
	require.Equal(t, 2, pt.lastPeerCount)
}

// A FROZEN GROUP TAKES NO WRITE until its freeze runs out: it is handing its
// state to another group, which took it at a cut.
func TestAFrozenGroupTakesNoWriteUntilItsFreezeEnds(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	g := onEngine(t, node, "frozen", quickTimeouts)
	require.NoError(t, g.Bootstrap([]peer.ID{node.ID()}))
	leading(t, g)

	g.Freeze(300 * time.Millisecond)
	cmd, err := encodeSetCommand("k", []byte("v"))
	require.NoError(t, err)
	_, err = g.Propose(cmd, time.Second)
	require.ErrorIs(t, err, ErrFrozen)
	require.Eventually(t, func() bool {
		resp, err := g.Propose(cmd, time.Second)
		return err == nil && resp.Error == nil
	}, 2*time.Second, 20*time.Millisecond, "the group never took writes again")
}

// AN EXPORT ASKED TO FREEZE cuts the leader's state at its last index, names its
// formation, and has it take no write meanwhile: nothing it commits after the cut
// escapes the merge.
func TestAnExportThatFreezesCutsWhereNothingFollowsUnseen(t *testing.T) {
	mn := peertest.Net(t)
	cl, cli := callerOf(t, mn, "export-freezes", sameStore)
	require.NoError(t, cl.Set("k", []byte("v"), time.Second))
	c := cl.(*cluster)

	exp, err := cli.ExportFSM(idOf(cl), time.Second)
	require.NoError(t, err)
	require.Equal(t, c.current().raft.Formation(), exp.formation)
	require.Equal(t, c.current().raft.LastIndex(), exp.cut)
	require.GreaterOrEqual(t, c.current().raft.AppliedIndex(), exp.cut)
	require.Equal(t, "v", string(exp.state["k"].Value))
	require.ErrorIs(t, cl.Set("after", []byte("v"), time.Second), ErrFrozen)
}

// A RECEIPT A MEMBER CANNOT YIELD ON IS REFUSED: one for another formation, or
// one whose cut stops before what the member committed.
func TestAMemberRefusesAReceiptThatDoesNotCoverIt(t *testing.T) {
	mn := peertest.Net(t)
	cl, cli := callerOf(t, mn, "receipt-refused", sameStore)
	require.NoError(t, cl.Set("k", []byte("v"), time.Second))
	m := cl.(*cluster).current()

	require.ErrorContains(t, cli.HealAck(idOf(cl), receipt{formation: newFormation(), cut: m.raft.CommitIndex()}), ErrReceiptNotOurs.Error())
	require.ErrorContains(t, cli.HealAck(idOf(cl), receipt{formation: m.raft.Formation(), cut: m.raft.CommitIndex() - 1}), ErrReceiptShort.Error())
	require.Same(t, m, cl.(*cluster).current(), "the member yielded on a receipt that did not cover it")
	_, found := cl.Get("k")
	require.True(t, found)
}

// PEERS THAT ARE NOT LIVE HOLD SO MANY EXCHANGES AND NO MORE, and never keep a
// live peer waiting: its liveness would lapse while dead ones time out.
func TestCandidatesHoldSoManyExchangesAndLivePeersAreNeverHeldBack(t *testing.T) {
	pt := newPeerTracker(strangerID(t))
	for range maxCandidateExchanges {
		require.True(t, pt.startExchange(strangerID(t)))
	}
	require.False(t, pt.startExchange(strangerID(t)), "a candidate exchange started past the cap")
	live := strangerID(t)
	pt.heardFrom(live)
	require.True(t, pt.startExchange(live), "a live peer was held back by candidates")
}

// A GROUP CLOSED SINCE BINDS TO NOTHING: a join that asked for offers before the
// group was taken down would otherwise label the group opened after it.
func TestAGroupClosedSinceBindsToNothing(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	old := onEngine(t, node, "closed-since", quickTimeouts)
	keep := onEngine(t, node, "keeps-engine", quickTimeouts)
	require.NoError(t, old.Close())
	again := onEngine(t, node, "closed-since", quickTimeouts)
	ours := newFormation()
	require.NoError(t, again.Bind(ours, standing{}))

	require.ErrorIs(t, old.Bind(newFormation(), standing{}), ErrShutdown)
	require.NoError(t, again.Close())
	reopened := onEngine(t, node, "closed-since", quickTimeouts)
	require.Equal(t, ours, reopened.Formation(), "a closed group's binding labelled the group after it")
	require.NotNil(t, keep)
}

// A LOG OF NO FORMATION IS NOT BOUND AFTER THE FACT: whichever formation it came
// from, binding it to another would mix the two.
func TestALogOfNoFormationIsNotBoundAfterTheFact(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	g := onEngine(t, node, "unbound-history", quickTimeouts)
	require.NoError(t, g.Bootstrap([]peer.ID{node.ID()}))
	leading(t, g)
	set(t, g, "k", "v")
	require.NoError(t, g.Close())
	require.NoError(t, node.Store().Delete(t.Context(), g.log.formationKey()))

	again := onEngine(t, node, "unbound-history", quickTimeouts)
	require.Nil(t, again.Formation())
	require.ErrorIs(t, again.Bind(newFormation(), standing{}), ErrUnboundHistory)
	require.Nil(t, again.Formation())
}

// A LOG HOLDS NO DATA while it holds only membership, a snapshot of it included,
// and holds some once a write is in it, or a snapshot of one; a group on a stopped
// engine says it holds some.
func TestALogHoldsNoDataUntilAWriteIsInItOrInItsSnapshot(t *testing.T) {
	mn := peertest.Net(t)
	node := newMockNode(t, mn)
	snapping := TimeoutConfig{HeartbeatTimeout: 50 * time.Millisecond, SnapshotThreshold: 2, TrailingLogs: 1}
	g := onEngine(t, node, "no-data", snapping)
	require.True(t, g.HoldsNoData(), "an empty log holds data")
	require.NoError(t, g.Bootstrap([]peer.ID{node.ID()}))
	leading(t, g)
	require.True(t, g.HoldsNoData(), "a log of membership holds data")
	// A THRESHOLD OF TWO SNAPSHOTS A LOG OF MEMBERSHIP on its own, and the explicit
	// one makes sure there is one: a snapshot of no write is still no data.
	require.NoError(t, g.Snapshot())
	require.True(t, g.HoldsNoData(), "a snapshot of membership holds data")
	set(t, g, "k", "v")
	require.False(t, g.HoldsNoData(), "a log with a write holds no data")
	require.NoError(t, g.Snapshot())
	require.False(t, g.HoldsNoData(), "a snapshot of a write holds no data")

	e := engineFor(newMockNode(t, mn))
	stopped, err := e.open("stopped", groupConfig{timeouts: quickTimeouts, machine: newKVFSM(t.Context(), node.Store(), "/raft/stopped", nil), store: node.Store()})
	require.NoError(t, err)
	require.NoError(t, stopped.Close())
	e.release()
	require.False(t, stopped.HoldsNoData(), "a group on a stopped engine says it holds nothing")
}

// wasBound is whether bindVia bound.
func wasBound(bound, _ bool) bool { return bound }

// A MEMBER JOINING HOLDING NOTHING TAKES ITS STANDING FROM THE OFFERS: nothing from
// a formation no leader wrote to, whose founders must vote, nor from one that does
// not name it; otherwise abstention at the highest term answered, once enough of
// the voters naming it answered to meet every majority it could have been in, with
// a pair in a group of two.
func TestAStandingIsTakenFromEnoughOfTheFormation(t *testing.T) {
	self, a, b, c, d := strangerID(t), strangerID(t), strangerID(t), strangerID(t), strangerID(t)
	ours, theirs := newFormation(), newFormation()
	five := []peer.ID{self, a, b, c, d}
	of := func(from peer.ID, term, last uint64, members []peer.ID) offer {
		return offer{from: from, formation: ours, members: members, term: term, lastTerm: last}
	}

	founding := []offer{of(a, 1, 1, five)}
	s, ok := standingIn(self, founding[0], founding)
	require.True(t, ok)
	require.Equal(t, standing{}, s, "a founder of a formation no leader wrote to abstains")

	two := []offer{of(a, 7, 6, five), of(b, 9, 6, five)}
	_, ok = standingIn(self, two[0], two)
	require.False(t, ok, "two of five answering cannot meet every majority self was in")

	three := append(two, of(c, 8, 7, five), offer{from: d, formation: theirs, term: 40, lastTerm: 40, members: five})
	s, ok = standingIn(self, three[0], three)
	require.True(t, ok)
	require.Equal(t, standing{floor: 9, abstain: true}, s, "another formation's term counted, or the floor is not the highest")

	pair := []offer{of(a, 5, 5, []peer.ID{self, a})}
	s, ok = standingIn(self, pair[0], pair)
	require.True(t, ok)
	require.Equal(t, standing{floor: 5, abstain: true, pair: a}, s)

	newcomer := []offer{of(a, 4, 4, []peer.ID{a, b, c})}
	s, ok = standingIn(self, newcomer[0], newcomer)
	require.True(t, ok, "a member the formation does not name waited for a quorum")
	require.Equal(t, standing{}, s, "a newcomer sits out elections it never voted in")

	shrunk := []offer{of(a, 6, 3, five), of(b, 6, 8, []peer.ID{self, a, b})}
	s, ok = standingIn(self, shrunk[0], shrunk)
	require.True(t, ok, "the voters were not read from the member holding the latest entry")
	require.True(t, s.abstain)
}
