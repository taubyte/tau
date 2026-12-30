package queue

import (
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// lateStore is a raft group as pkg/raft answers a leader that keeps leading: a Batch
// that timed out was still taken into the log and commits behind the next entry the
// leader commits, while a Barrier, a read index, answers only what is committed.
type lateStore struct {
	*raft.MockCluster
	slowNext bool
	pending  [][]raft.BatchOp
}

func (s *lateStore) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	if s.slowNext {
		s.slowNext = false
		s.pending = append(s.pending, ops)
		return raft.ErrApplyTimeout
	}
	for _, p := range s.pending {
		if err := s.MockCluster.Batch(p, timeout); err != nil {
			return err
		}
	}
	s.pending = nil
	return s.MockCluster.Batch(ops, timeout)
}

func lateJobs(t *testing.T, now *time.Time) (*lateStore, *Queue) {
	t.Helper()
	store := &lateStore{MockCluster: raft.NewMockCluster()}
	group, err := NewGroup(store, WithClock(func() time.Time { return *now }))
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := group.Open(Config{Name: "jobs", VisibilityTimeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return store, jobs
}

// A claim whose entry timed out and landed holds the item: the next claim, after the
// clock moved, must not write a second claimed key for it.
func TestAClaimThatTimedOutAndLandedHoldsTheItem(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	store, jobs := lateJobs(t, &now)
	if err := jobs.Push("a", []byte("a")); err != nil {
		t.Fatal(err)
	}

	store.slowNext = true
	if _, err := jobs.Claim(); err == nil {
		t.Fatal("the first claim's entry was meant to time out")
	}
	now = now.Add(time.Second)
	if second, err := jobs.Claim(); err == nil {
		t.Errorf("handed out at %s while the first claim, which landed, holds it: attempt %d",
			now.Format(time.TimeOnly), second.Attempt)
	}

	now = now.Add(time.Minute - time.Second)
	again, err := jobs.Claim()
	if err != nil {
		t.Fatalf("once the first claim's deadline passed: %v", err)
	}
	if again.Attempt != 2 {
		t.Errorf("attempt %d, where the first claim was attempt 1", again.Attempt)
	}
	if _, err := jobs.Claim(); err == nil {
		t.Error("one item handed out twice at once")
	}
}

// A push whose entry timed out and landed, sent again once the clock moved, is one
// item, not a second ready key for it.
func TestAPushThatTimedOutAndWasSentAgainIsOneItem(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	store, jobs := lateJobs(t, &now)

	store.slowNext = true
	if err := jobs.Push("a", []byte("a")); err == nil {
		t.Fatal("the first push's entry was meant to time out")
	}
	now = now.Add(time.Second)
	if err := jobs.Push("a", []byte("a")); err != nil {
		t.Fatalf("the push sent again: %v", err)
	}
	first, err := jobs.Claim()
	if err != nil {
		t.Fatal(err)
	}
	if second, err := jobs.Claim(); err == nil {
		t.Errorf("one item handed out twice at once: attempts %d and %d", first.Attempt, second.Attempt)
	}
}

// A Barrier after a failed Batch is an entry of its own, and only the first after it.
func TestABarrierAfterAFailedBatchCommitsAnEntry(t *testing.T) {
	now := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	store, jobs := lateJobs(t, &now)
	store.slowNext = true
	if err := jobs.Push("a", []byte("a")); err == nil {
		t.Fatal("the push's entry was meant to time out")
	}
	if len(store.pending) != 1 {
		t.Fatalf("%d entries waiting, want the push's", len(store.pending))
	}
	store.slowNext = true
	if err := jobs.group.store.Barrier(time.Second); err == nil {
		t.Fatal("the barrier's own entry was meant to time out")
	}
	if err := jobs.group.store.Barrier(time.Second); err != nil {
		t.Fatal(err)
	}
	if len(store.pending) != 0 {
		t.Error("the barrier after a failed batch left the batch uncommitted")
	}

	store.slowNext = true
	if err := jobs.group.store.Barrier(time.Second); err != nil {
		t.Fatalf("a barrier with nothing failed before it: %v", err)
	}
	if !store.slowNext {
		t.Error("a barrier with nothing failed before it wrote an entry")
	}
}
