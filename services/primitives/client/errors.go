package client

import "errors"

// Named refusals; status.go is the one table turning them into statuses and back.

var (
	// ErrNoClock is a window handed to a node that finds no worker to read crons
	// from and fire them through. It is REFUSED and never answered empty: a tasking
	// the leader believes was done is a minute nobody fires.
	ErrNoClock = errors.New("primitives: this node runs no clock")

	// ErrNoProject, ErrNoEnvironment and ErrNoID are an address with a hole in
	// it. They are separate so a caller is told which part it left out.
	ErrNoProject     = errors.New("primitives: no project")
	ErrNoEnvironment = errors.New("primitives: no environment")
	ErrNoID          = errors.New("primitives: no resource id")

	// ErrNotDeclared is an id this deployment does not name. It is NotFound and
	// never an empty answer: a caller handed nothing for a queue that does not
	// exist would believe it had sent work nobody will ever run.
	ErrNotDeclared = errors.New("primitives: this deployment declares no such resource")

	// ErrNotASync is an id that names something else — a database, a bucket.
	ErrNotASync = errors.New("primitives: that id is not a sync resource")

	// ErrNotACache is a cache call on an id naming something else.
	ErrNotACache = errors.New("primitives: that id is not a cache")

	// ErrNoEntry is a key the cache does not hold, or holds expired.
	ErrNoEntry = errors.New("primitives: the cache holds no such entry")

	// ErrNoKey is a cache call naming no key.
	ErrNoKey = errors.New("primitives: no cache key")

	// ErrWrongType is a queue call on a log, or the other way round. The two
	// types are two operation surfaces and a log has nothing to claim. It is
	// the CALLER's mistake, which is why it is told apart from the one below.
	ErrWrongType = errors.New("primitives: that resource is not of that type")

	// ErrTypeUnserved is a `sync` type this service does not serve YET. An
	// operator reading "that resource is not a queue" about their lock would go
	// looking for a config mistake they did not make.
	ErrTypeUnserved = errors.New("primitives: this service does not serve that sync type yet")

	// ErrConsensusUnserved is a resolution this service does not keep, refused by name
	// rather than served weaker than written.
	ErrConsensusUnserved = errors.New("primitives: this service does not keep that consensus")

	// ErrInstanceUnserved is a Ref naming one instance of a sync. The `sync` kind has
	// no `instances:` block, so no project can declare one.
	ErrInstanceUnserved = errors.New("primitives: this service does not serve one instance of many yet")

	// ErrNoInstance is a call naming no instance of a cache that holds many, or
	// naming an empty one.
	ErrNoInstance = errors.New("primitives: that cache holds many instances; name one")

	// ErrInstanceUndeclared is a call naming an instance of a cache that holds one.
	ErrInstanceUndeclared = errors.New("primitives: that cache holds one instance")

	// ErrNoItemID is a send with no identity. The id is what makes a repeated
	// send a no-op instead of a second copy of the work, so a queue cannot
	// invent one.
	ErrNoItemID = errors.New("primitives: no item id")

	// ErrStartWithRun is a start that names a run. A start's run is the queue's to
	// number, so a start naming one is a hand-off and a start at once.
	ErrStartWithRun = errors.New("primitives: a start names no run; the queue numbers it")

	// ErrNoRecordID is an append with no identity. The id is what lets a repeated
	// append answer where the first one landed instead of landing twice.
	ErrNoRecordID = errors.New("primitives: no record id")

	// ErrTooLarge is one record or one item bigger than this service takes. It
	// is the ABI's ceiling rather than a policy: the bytes cross as one
	// list<u8> and are materialised whole on both sides, and a queue item lives
	// inline in a state machine every voter holds in memory.
	ErrTooLarge = errors.New("primitives: that is larger than this service accepts")

	// ErrBadCursor is a position this log never issued, or one whose records
	// retention has already dropped. Its own arm because a caller FIXES it — by
	// starting from the beginning — rather than retrying it.
	ErrBadCursor = errors.New("primitives: that is not a position this log can read from")

	// ErrQueueFull is a send that would take a queue past its declared size. A
	// retry, once the queue's consumers have drained it, is the caller's answer.
	ErrQueueFull = errors.New("primitives: the queue is at its declared size")

	// ErrNoSuchDelivery is a settle for an item the queue does not hold.
	ErrNoSuchDelivery = errors.New("primitives: this queue holds no such item")

	// ErrStaleDelivery is a settle whose claim the queue no longer recognises:
	// it expired and the item was redelivered or dead-lettered. The caller's
	// work was NOT applied and must not be treated as if it were.
	ErrStaleDelivery = errors.New("primitives: that delivery is stale")
)

// ErrForming is a call that arrived before this node's consensus formed: a retry,
// never a miss. The group forms in the background rather than blocking a request on
// raft.New's bootstrap timeout.
var ErrForming = errors.New("primitives: this node's consensus is still forming")

// ErrNoLinks is a cache whose copies are linked over pubsub, asked of a node with no
// pubsub to link them over. Another node may serve it.
var ErrNoLinks = errors.New("primitives: this node has no pubsub to link a cache's copies over")

// ErrClosed is a call on a node that is shutting down. It is NOT ErrForming,
// which is the distinction a caller acts on: told "forming" it retries here and
// waits for something that will never come.
var ErrClosed = errors.New("primitives: this node has closed its consensus")

// ErrNotLeading is a write on a node that does not hold this namespace's
// leadership. It is a RETRY: one node at a time may write, and which one is a
// fact the caller can act on rather than a failure of the resource.
var ErrNotLeading = errors.New("primitives: this node is not the one that may write")

// ErrUncertain is a write raft took but did not confirm in time, because its leader
// lost leadership or the commit outlasted its bound: raft may still commit it, so it
// may have landed. It is a retry only for a write that carries an id, whose repeat is
// recognised wherever it lands.
var ErrUncertain = errors.New("primitives: the write was taken but not confirmed, so it may have landed")

// ErrLeadMoved is a call on a cache the leader alone holds, made while this node's
// lead changed under it: it was answered from entries of a lead that is over, which
// the next one does not keep, so the answer is not given. It is a retry, and never
// sent on. A write so refused is ErrUncertain too: it may have reached those
// entries, as any cache write a caller retries may have.
var ErrLeadMoved = errors.New("primitives: this node's lead changed while it answered from the cache it holds as leader")

// NotLeading is that refusal with the leader's name on it. The service names the
// leader and does not dial it: forwarding would be a second write path.
type NotLeading struct{ Leader string }

func (e NotLeading) Error() string {
	if e.Leader == "" {
		return ErrNotLeading.Error() + ": and no node leads it yet"
	}
	return ErrNotLeading.Error() + ": " + e.Leader + " does"
}

func (e NotLeading) Unwrap() error { return ErrNotLeading }
