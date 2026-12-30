package queue

import (
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// settling is a store whose Barrier, after a Batch that failed, commits an entry of
// its own: a Batch that timed out can still commit later, and a read index does not
// wait for an entry the log holds but has not committed. An entry committed behind
// it does.
//
// It is the Group's store, and every caller of its Batch and Barrier holds the
// Group's lock, which guards unsettled: no write can fail between the settling entry
// and the flag clearing.
type settling struct {
	Store
	unsettled bool
}

// settledKey is the key the settling entry deletes. No caller may write it
// ([ErrReservedKey]): a value there would be deleted by the next settling entry.
const settledKey = rootSegment + "/settled"

func (s *settling) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	err := s.Store.Batch(ops, timeout)
	if err != nil {
		s.unsettled = true
	}
	return err
}

func (s *settling) Barrier(timeout time.Duration) error {
	if !s.unsettled {
		return s.Store.Barrier(timeout)
	}
	if err := s.Store.Batch([]raft.BatchOp{del(settledKey)}, timeout); err != nil {
		return err
	}
	s.unsettled = false
	return nil
}
