package raft

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

// simKernel rechecks raft's promises every round of a simulation. It reads what the
// simulation knows of its nodes (up or down, which side of a partition, whether
// their loop ticks) and what each member answers and applies, and decides nothing a
// group decides: the engine is the thing checked, so the kernel shares none of it.
//
//   - a group has at most one leader in a term;
//   - an index applies one command, on every member and every incarnation;
//   - a member's term and commit never go back while it keeps its store;
//   - a member names only a member of its group as leader, and does not go on
//     naming one it cannot hear: past two election timeouts it names none.
type simKernel struct {
	t testing.TB
	// patience is how many rounds a member that ticks may name a leader it cannot hear.
	patience int
	layout   map[string][]peer.ID
	leaders  map[string]map[uint64]peer.ID
	applied  map[string]map[uint64]string
	members  map[simMember]*memberRecord
	round    int
}

// simMember is one node's member of one group.
type simMember struct {
	node  peer.ID
	group string
}

// memberRecord is what the kernel last saw of a member over the store it has now.
type memberRecord struct {
	term, commit uint64
	// named is the leader the member names, and deaf how many rounds it has ticked
	// naming it while that leader could not reach it.
	named peer.ID
	deaf  int
}

// newSimKernel takes its patience from the timing the groups are configured with:
// a group ticks once its interval has passed, at most once a round.
func newSimKernel(t testing.TB, timing TimeoutConfig) *simKernel {
	tick := max(time.Millisecond, timing.HeartbeatTimeout/electionTicks)
	roundsPerTick := int((tick + engineResolution - 1) / engineResolution)
	return &simKernel{
		t:        t,
		patience: 3 * electionTicks * roundsPerTick,
		layout:   map[string][]peer.ID{},
		leaders:  map[string]map[uint64]peer.ID{},
		applied:  map[string]map[uint64]string{},
		members:  map[simMember]*memberRecord{},
	}
}

func (k *simKernel) group(name string, members []peer.ID) {
	k.layout[name] = members
	k.leaders[name] = map[uint64]peer.ID{}
	k.applied[name] = map[uint64]string{}
}

// apply is a member applying cmd at index.
func (k *simKernel) apply(m simMember, index uint64, cmd []byte) {
	if was, ok := k.applied[m.group][index]; ok && was != string(cmd) {
		k.t.Fatalf("kernel, round %d: %s applied two commands at index %d, the second on %s", k.round, m.group, index, m.node.ShortString())
	}
	k.applied[m.group][index] = string(cmd)
}

// lost is a node whose store was replaced: what it said before binds it no more.
func (k *simKernel) lost(node peer.ID) {
	for m := range k.members {
		if m.node == node {
			delete(k.members, m)
		}
	}
}

// observe checks every member of every node that is up, after a round.
func (k *simKernel) observe(s *sim) {
	k.round = s.net.round
	for _, n := range s.nodes {
		if !n.up {
			continue
		}
		for name, sg := range n.groups {
			k.member(s, n, simMember{node: n.id, group: name}, sg.g)
		}
	}
}

func (k *simKernel) member(s *sim, n *simNode, m simMember, g *group) {
	rec, ok := k.members[m]
	if !ok {
		rec = &memberRecord{}
		k.members[m] = rec
	}
	term, commit := g.Term(), g.CommitIndex()
	if term < rec.term {
		k.t.Fatalf("kernel, round %d: %s on %s went back from term %d to %d", k.round, m.group, m.node.ShortString(), rec.term, term)
	}
	if commit < rec.commit {
		k.t.Fatalf("kernel, round %d: %s on %s went back from commit %d to %d", k.round, m.group, m.node.ShortString(), rec.commit, commit)
	}
	rec.term, rec.commit = term, commit

	if g.State() == Leader {
		if was, ok := k.leaders[m.group][term]; ok && was != m.node {
			k.t.Fatalf("kernel, round %d: %s has two leaders in term %d: %s and %s", k.round, m.group, term, was.ShortString(), m.node.ShortString())
		}
		k.leaders[m.group][term] = m.node
	}

	named, ok := g.Leader()
	if !ok {
		rec.named, rec.deaf = "", 0
		return
	}
	if !slices.Contains(k.layout[m.group], named) {
		k.t.Fatalf("kernel, round %d: %s on %s names %s, no member of the group, as its leader", k.round, m.group, m.node.ShortString(), named.ShortString())
	}
	if named != rec.named {
		rec.named, rec.deaf = named, 0
	}
	if named == m.node || n.still || s.reaches(named, m.node) {
		rec.deaf = 0
		return
	}
	rec.deaf++
	if rec.deaf > k.patience {
		k.t.Fatalf("kernel, round %d: %s on %s has named %s for %d rounds while it could not hear it", k.round, m.group, m.node.ShortString(), named.ShortString(), rec.deaf)
	}
}

// refusal is a testing.TB that keeps the first thing the kernel refused rather than
// failing on it.
type refusal struct {
	testing.TB
	said string
}

func (r *refusal) Fatalf(format string, args ...any) {
	if r.said == "" {
		r.said = fmt.Sprintf(format, args...)
	}
}

// kernelUnder is a group of three that has elected and committed, and a follower of
// it, its kernel refusing into what it returns rather than failing the test.
func kernelUnder(t *testing.T) (*sim, *simNode, *refusal) {
	s := newSim(t, 1, 3, map[string][]int{"a": {0, 1, 2}})
	leader := s.written("a", 1)
	r := &refusal{TB: t}
	s.kernel.t = r
	return s, s.otherThan("a", leader), r
}

// The kernel's rules, each shown a raft that broke it: the engine's state is set to
// what a bug would leave, as a compiled object is mutated for the compile's kernel.

func TestTheKernelRefusesTwoCommandsAtOneIndex(t *testing.T) {
	s, follower, r := kernelUnder(t)
	s.kernel.apply(simMember{node: follower.id, group: "a"}, 1000, []byte("x"))
	require.Empty(t, r.said)
	s.kernel.apply(simMember{node: s.nodes[0].id, group: "a"}, 1000, []byte("y"))
	require.Contains(t, r.said, "applied two commands at index 1000")
}

func TestTheKernelRefusesATermOrACommitThatGoesBack(t *testing.T) {
	s, follower, r := kernelUnder(t)
	g := follower.groups["a"].g
	g.mu.Lock()
	g.term--
	g.mu.Unlock()
	s.kernel.observe(s)
	require.Contains(t, r.said, "went back from term")

	r.said = ""
	g.mu.Lock()
	g.commit--
	g.mu.Unlock()
	s.kernel.observe(s)
	require.Contains(t, r.said, "went back from commit")

	// a node whose store was replaced starts again from nothing
	r.said = ""
	s.kernel.lost(follower.id)
	g.mu.Lock()
	g.term, g.commit = 0, 0
	g.mu.Unlock()
	s.kernel.observe(s)
	require.Empty(t, r.said)
}

func TestTheKernelRefusesTwoLeadersInATerm(t *testing.T) {
	s, follower, r := kernelUnder(t)
	g := follower.groups["a"].g
	g.mu.Lock()
	g.state = Leader
	g.mu.Unlock()
	s.kernel.observe(s)
	require.Contains(t, r.said, "has two leaders in term")
}

// With no patience at all, a follower naming its leader the round after the leader
// died is refused: the rule, apart from how long the engine takes to keep it.
func TestTheKernelRefusesALeaderNamedThatCannotBeHeard(t *testing.T) {
	s, follower, r := kernelUnder(t)
	leader := s.leading("a")
	s.kernel.patience = 0
	s.crash(leader, false)
	s.step()
	require.Contains(t, r.said, "has named "+leader.id.ShortString())
	require.Contains(t, r.said, "a on "+follower.id.ShortString())
}

// reaches says from is up and on to's side of any partition.
func (s *sim) reaches(from, to peer.ID) bool {
	n := s.node(from)
	return n != nil && n.up && s.net.side[from] == s.net.side[to]
}
