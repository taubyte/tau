package raft

import (
	"context"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// Groups opens consensus groups on a node: each namespace is one group, and its
// members are whichever nodes open it, found by discovery.
type Groups interface {
	Group(namespace string, opts ...Option) (Cluster, error)
}

// Entries takes a group's entries: bytes that are not key-value writes, which a
// caller's own store proposes and applies, such as musql's replication.Quorum.
// Apply runs on every member, in log order, once per committed entry.
//
// WHAT ENTRIES APPLY IS NOT IN THE GROUP'S STATE. A snapshot, an export and a
// healing merge carry the key-value state only, so a member restored from a
// snapshot, or one yielding in a healed split, gets the caller's state some other
// way (musql: its own transport and images). A snapshot carries Mark, how far
// Apply had got when it was taken, and a member restored from it is handed that
// mark through Restored: its own state may be behind it until it catches up.
type Entries interface {
	Apply(ctx context.Context, entry []byte) error
	Mark() ([]byte, error)
	Restored(mark []byte) error
}

type Cluster interface {
	Close() error

	Namespace() string

	// Set returns ErrNotLeader on a member that does not lead.
	Set(key string, value []byte, timeout time.Duration) error

	// Get reads local committed state, stale on a follower unless after a Barrier.
	// false is both an absent key and a failed read: a caller acting on absence
	// uses TryGet. A double embedding MockCluster that overrides Get must override
	// TryGet too, or the override is never consulted.
	Get(key string) ([]byte, bool)

	// TryGet retrieves a value by key and reports a failed read as an error
	// rather than as an absent key. A caller that acts on absence — by
	// allocating from zero, by treating a key as free — MUST use this one.
	TryGet(key string) ([]byte, bool, error)

	// Delete returns ErrNotLeader on a member that does not lead.
	Delete(key string, timeout time.Duration) error

	// Batch applies ops in one log entry; ErrNotLeader on a member that does not
	// lead.
	Batch(ops []BatchOp, timeout time.Duration) error

	// Keys is every key with prefix. A scan that fails partway is an error, never
	// the keys read before it.
	Keys(prefix string) ([]string, error)

	// Apply replicates raw bytes for a custom FSM. timeout must be in
	// (0, MaxApplyTimeout], else ErrInvalidTimeout; ErrNotLeader on a member that
	// does not lead.
	Apply(cmd []byte, timeout time.Duration) (FSMResponse, error)

	// Propose replicates an entry for the group's Entries and returns once it is
	// committed and applied on this member. ErrNotLeader on a member that does not
	// lead; ErrNoEntries when the group was opened without Entries.
	Propose(entry []byte, timeout time.Duration) error

	// Barrier ensures all preceding operations are committed
	Barrier(timeout time.Duration) error

	IsLeader() bool

	// Leadership is this node's member of the group and the term it is in now, and
	// whether it leads in it.
	Leadership() (Leadership, bool)

	// Settled reports whether this member leads and has applied everything
	// committed before it led: what a Barrier waits for, answered without waiting.
	Settled() bool

	Leader() (peer.ID, error)

	State() State

	WaitForLeader(ctx context.Context) error

	Members() ([]Member, error)

	// AddVoter adds a peer as a voting member (leader only)
	AddVoter(id peer.ID, timeout time.Duration) error

	// RemoveServer removes a node from the cluster (leader only)
	RemoveServer(id peer.ID, timeout time.Duration) error

	TransferLeadership() error
}

// Member is one node of a group, and whether it votes.
type Member struct {
	ID    peer.ID
	Voter bool
}

// Leadership is one member of a cluster in one term, as this node knows it. Two are
// equal only when they name the same member in the same term.
type Leadership struct {
	member *member
	term   uint64
}

// State is where a member stands in its group.
type State uint8

const (
	Follower State = iota
	Candidate
	Leader
	Shutdown
)

func (s State) String() string {
	switch s {
	case Follower:
		return "Follower"
	case Candidate:
		return "Candidate"
	case Leader:
		return "Leader"
	case Shutdown:
		return "Shutdown"
	}
	return "Unknown"
}

// FSM is what a group applies its log to: every group runs the KV machine.
type FSM interface {
	// Apply applies one committed command, at index.
	Apply(index uint64, command []byte) FSMResponse
	// Snapshot is the whole machine, as bytes Restore takes back.
	Snapshot() ([]byte, error)
	// Restore replaces the machine with what Snapshot gave.
	Restore(snapshot []byte) error
	Get(key string) ([]byte, bool)
	TryGet(key string) ([]byte, bool, error)
	Keys(prefix string) ([]string, error)
	// ExportState returns full KV state (CRDT entries) for merge/heal
	ExportState() (map[string]CRDTEntry, error)
}

type ClusterInfoResponse struct {
	LeaderID    string
	Term        uint64
	LastIndex   uint64
	MemberCount int
	NodeID      string
	Formation   []byte
	Members     []peer.ID
}

type FSMResponse struct {
	Error error
	Data  []byte
}

// Exactly one of Set or Delete is non-nil.
type BatchOp struct {
	Set    *SetCommand
	Delete *DeleteCommand
}

// Queue is a replicated FIFO over a Cluster's KV, its keys under a prefix
// derived from its name. Pushing an id already queued is a no-op.
type Queue interface {
	Push(id string, data []byte, timeout time.Duration) error
	Pop(timeout time.Duration) (id string, data []byte, err error)
	// Peek is the head, or ErrQueueEmpty.
	Peek() (id string, data []byte, err error)
	Len() (int, error)
	Close() error
}
