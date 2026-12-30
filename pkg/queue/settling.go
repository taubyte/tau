package queue

import (
	"sync/atomic"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// settling is a store whose Barrier, after a Batch that failed, commits an entry of
// its own: a Batch that timed out can still commit later, and a read index does not
// wait for an entry the log holds but has not committed. An entry committed behind
// it does.
type settling struct {
	Store
	unsettled atomic.Bool
}

const settledKey = "queue/settled"

func (s *settling) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	err := s.Store.Batch(ops, timeout)
	if err != nil {
		s.unsettled.Store(true)
	}
	return err
}

func (s *settling) Barrier(timeout time.Duration) error {
	if !s.unsettled.Load() {
		return s.Store.Barrier(timeout)
	}
	if err := s.Store.Batch([]raft.BatchOp{del(settledKey)}, timeout); err != nil {
		return err
	}
	s.unsettled.Store(false)
	return nil
}
