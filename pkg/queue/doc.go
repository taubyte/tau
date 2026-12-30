// Package queue is a replicated work queue with claim, visibility timeout,
// acknowledgement, attempt counting and a dead letter (the SQS shape) over any
// replicated store with a single writer and an atomic multi-key write.
//
// pkg/raft's Queue pops before the consumer acts, so a crashed consumer loses the
// work. This implements the semantics v2's schema declares for the queue kind and
// knows nothing about builds, projects or any resource.
//
// # The state machine
//
// An item is in exactly one of three places, named by its id and its run:
//
//	ready   — waiting, with the time it becomes deliverable
//	claimed — handed to a consumer, with the deadline the claim expires at
//	dead    — in the dead-letter queue, which is another Queue over the same store
//
// Every transition is one Batch, one entry in the replicated log, so an item is
// never in neither place. A producer may withdraw an unclaimed item; a claimed one
// it may not, because the claim is the mutual exclusion.
//
//	Push   -> ready(now+Delay)
//	Start  -> ready(now+Delay) under a new run, or nothing inside the last one's window
//	Claim  -> ready -> claimed(now+VisibilityTimeout), Attempts+1
//	Ack    -> claimed -> gone, or -> done(Remember) while Remember is ahead
//	Nack   -> claimed -> ready(now+backoff) or -> dead
//	Remove -> ready -> gone
//	expiry -> claimed -> ready(deadline+backoff) or -> dead
//	Sweep  -> done or start window whose time has come -> gone
//
// A Queue holds no state beyond its configuration; a process that dies mid-claim
// leaves the item claimed, and the claim expires.
//
// # An item is held until it is forgotten
//
// A push of an item the queue holds is a no-op. It holds an item while it waits or
// is claimed, and past its ack until the [Item.Remember] it was pushed with: a done
// mark carrying no payload. That is for a consumer handing its own item's id on. If
// it pushes and then stops before acking, its item comes back, and by then the queue
// it pushed to may have acked the id; without the mark the second push would be a
// second item, and the work after it would run twice. The window is the sender's to
// give because only the sender knows how long its own item can come back
// ([Delivery.Horizon]), and the receiving queue does not know the sender's budget.
// Its time travels in the entry: the mark's key carries it, and only the leader
// compares it with a clock, when it decides a push or a sweep. The window bounds
// the hold, and a delivery that comes back later than its horizon, behind a backlog
// or under a budget redeployed larger, finds the mark gone and pushes again.
//
// # A run is an id started again
//
// An item is its id and its run ([Item.Run]); zero is no run. [Queue.Start] begins a
// run of an id under a number the group's counter gives, in the entry that takes the
// start, so every replica holds the one the leader chose, and no two starts on one
// group ever share it. A consumer handing a run's item on pushes the id with the
// delivery's run, so two runs of one id are two items in every queue they reach, and
// a mark one run left never holds another: a run started again after an earlier one
// finished runs every step. A start remembers until a time the starter gives that a
// start of its id is the run it began, so a starter asking again inside that window
// adds nothing, whatever has become of the run since. Past it, a start is a new run.
//
// # Enforcement is lazy
//
// Expired claims and exhausted items are moved by the scan at the top of Claim and
// by [Queue.Sweep], the same pass without a claim, never by a background goroutine.
// A sweeper would write, so it would have to follow leadership and could silently
// stop; on the claim path enforcement runs where the invariant could be violated.
// Claimed keys are ordered by deadline, so the scan stops at the first future one.
// [Queue.Sweep] covers an exhausted item when nobody claims again.
//
// # The leader is the only writer
//
// Push, Start, Claim, Ack, Nack, Remove and Sweep check leadership first and return
// [ErrNotLeader] (raft.ErrNotLeader) before doing any work, so a follower consumes
// nothing. [Queue.Depth] works anywhere and may be stale. Every method that reads
// before it writes issues a Barrier, so a fresh leader cannot read a stale ready set
// and hand out an item its predecessor claimed. A write that failed, as one that timed
// out, may still land, and a barrier does not wait for an entry that is not
// committed yet: the first barrier after a failed write commits an entry of its own,
// behind which the failed one has landed or never will. That entry deletes
// queue/settled, a key of the group's that no caller may write ([ErrReservedKey]).
//
// # Exclusivity
//
// A claim is exclusive because writes commit only on the leader, that process reads
// behind a barrier, and inside it every transition of every queue over one store
// takes the [Group]'s lock. The lock is the group's because a caller can open one
// name twice; queues are opened only from a group, so a second writer of a name is
// not constructible. It also covers the move into the dead-letter queue, and the run
// counter every queue of the group reads and advances. The store has no
// compare-and-swap, so there is nothing else to arbitrate with. One store carries one
// group: two would each read the counter and give one number twice.
package queue
