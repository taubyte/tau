package jobs

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// reconcile walks the open rows for a job whose event was written and whose queue
// item was not (a crash between the two writes), withdraws the items of jobs that
// ended lately, then expires what finished long ago. It is the leader's alone, as
// every queue write is. Re-queueing is safe by queue.Push's own dedup; the age gate
// keeps the pass from a Push and barrier per open job.
func (s *server) reconcile() error {
	if err := s.lead(); err != nil {
		return err
	}

	cutoff := s.cfg.Queue.VisibilityTimeout + s.cfg.BuildTimeout
	now := s.now()

	ctx, stop := context.WithTimeout(context.Background(), s.cfg.Queue.ApplyTimeout)
	defer stop()
	keys, err := s.records.List(ctx, openRoot())
	if err != nil {
		return errUnavailable("listing the open rows: %v", err)
	}
	// One mend per job, however many openings it has rows for.
	mended := map[string]bool{}
	for _, key := range keys {
		// BOTH halves, not just the id: mend deletes this job's rows, and an
		// entry whose key it was merely handed cannot say what it deletes.
		repositoryKey, id, err := parseOpenRow(key)
		if err != nil {
			return errInternal("%v", err)
		}
		if mended[repositoryKey+"\x00"+id] {
			continue
		}
		mended[repositoryKey+"\x00"+id] = true
		if err := s.mend(repositoryKey, id, now, cutoff); err != nil {
			return err
		}
	}

	ended, err := s.retentionRows()
	if err != nil {
		return err
	}
	if err := s.withdrawEnded(ended, now); err != nil {
		return err
	}
	return s.expire(ended, now)
}

// retentionRows is the retention rows, oldest first.
func (s *server) retentionRows() ([]string, error) {
	ctx, stop := context.WithTimeout(context.Background(), s.cfg.Queue.ApplyTimeout)
	defer stop()
	keys, err := s.records.List(ctx, terminalRows())
	if err != nil {
		return nil, errUnavailable("listing the retention rows: %v", err)
	}
	slices.Sort(keys)
	return keys, nil
}

// withdrawEnded withdraws the waiting items of the jobs that ended lately, rows
// being the retention rows in order. An item outlives its job's end only where the
// end was written before the queue was told: a cancel whose withdrawal did not
// land, or a run whose node went before its ack, whose claim lapses within a lease
// and is swept back by the claim loop. So lately is a lease, a claim cycle and two
// passes: one that may find the item claimed rather than waiting, one after its
// claim lapsed. An item older than that is dropped by its next delivery. A claim
// still live is its run's to settle, and a queue with nothing waiting has nothing
// to withdraw.
func (s *server) withdrawEnded(rows []string, now time.Time) error {
	waiting, _, err := s.work.Depth()
	if err != nil {
		return errUnavailable("reading the queue's depth: %v", err)
	}
	if waiting == 0 {
		return nil
	}

	since := now.Add(-s.cfg.Queue.VisibilityTimeout - s.cfg.ClaimInterval - 2*s.cfg.ReconcileEvery).Unix()
	for _, key := range slices.Backward(rows) {
		unix, id, err := parseTerminalRow(key)
		if err != nil {
			return errInternal("%v", err)
		}
		if unix < since {
			return nil
		}
		if err := s.withdrawIfEnded(id); err != nil {
			return err
		}
	}
	return nil
}

// withdrawIfEnded is one ended job's item withdrawn, one section, so a reopening
// on this node is ordered around it: a job reopened since keeps its item.
func (s *server) withdrawIfEnded(id string) error {
	return s.withJobUnbarriered(id, func(j *held) error {
		if !j.found() || !j.rec().terminal() {
			return nil
		}
		return j.withdraw()
	})
}

// expire erases the jobs that finished longer than JobRetention ago, oldest first,
// rows being the retention rows in order. What a deployment runs is manifests', so
// a build outlives its job.
func (s *server) expire(rows []string, now time.Time) error {
	cutoff := now.Add(-s.cfg.JobRetention).Unix()
	for _, key := range rows {
		unix, id, err := parseTerminalRow(key)
		if err != nil {
			return errInternal("%v", err)
		}
		if unix >= cutoff {
			return nil
		}
		if err := s.expireJob(id, unix); err != nil {
			return err
		}
	}
	return nil
}

// expireJob is one expired job, one section: the job the row names, if it still ended
// at the second the row says.
func (s *server) expireJob(id string, retained int64) error {
	return s.withJob(id, func(j *held) error {
		rec := j.rec()
		if !j.found() || !rec.terminal() || rec.UpdatedAt != retained {
			return j.writes().dropStaleRetained(retained).commit("dropping the stale retention row of")
		}
		return j.writes().erase().commit("erasing")
	})
}

// mend is one job of the walk, one section per job so the pass never stalls Cancel
// and claims. An ended job loses the open rows of the events its read saw, and no
// others, so a reopening this replica has not seen keeps its row (AGENTS.md rule
// 5); a job with no events loses the rows older than the cutoff. Neither needs a
// barrier: the rows say which decision wrote them. The push needs none either:
// Push dedups, and a stale item is dropped by begin.
func (s *server) mend(repositoryKey, id string, now time.Time, cutoff time.Duration) error {
	return s.withJobUnbarriered(id, func(j *held) error {
		var drop *entry
		switch {
		case !j.found():
			drop = j.writes().dropOrphanedOpen(repositoryKey, now.Add(-cutoff))
		case j.rec().terminal():
			drop = j.writes().dropClosedOpen(repositoryKey)
		case now.Sub(time.Unix(j.rec().UpdatedAt, 0)) < cutoff:
			return nil
		default:
			if err := j.push(); err != nil {
				return fmt.Errorf("re-queueing job %s: %w", id, err)
			}
			return nil
		}
		if drop.empty() {
			return nil
		}
		return drop.commit("dropping the stale open rows of")
	})
}
