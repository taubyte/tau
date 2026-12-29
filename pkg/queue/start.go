package queue

import (
	"fmt"
	"math"
	"strconv"
	"time"
)

// Start begins a run of id: it pushes the run's first item under a run number no
// start on this group gave before, and holds until `until` that a start of id is
// that run. A start of id while it holds is a no-op, whatever has become of the
// run's item since; the window is the first start's, and a repeat does not stretch
// it. Once `until` has passed, a start of id is a new run under a new number, beside
// any run of id still going. A time not after now holds nothing.
//
// `until` is the starter's to give, because only the starter knows how long it may
// ask again. The number is the group's counter, advanced in the entry that takes the
// start, so every replica holds the number the leader chose. It is the group's and
// not the queue's so that a run is never taken for another wherever it entered: a
// workflow whose start moves to another step still never repeats a number.
func (q *Queue) Start(id string, data []byte, until time.Time) error {
	if id == "" {
		return ErrEmptyID
	}

	q.group.mu.Lock()
	defer q.group.mu.Unlock()

	if err := q.prepare(); err != nil {
		return err
	}

	now := q.group.now()
	live, lapsed := q.started(id, now)
	if live {
		return nil
	}
	run, err := q.nextRun()
	if err != nil {
		return err
	}
	ops, err := q.adding(Item{ID: id, Run: run, Data: data}, now)
	if err != nil {
		return err
	}
	if len(ops) == 0 {
		return fmt.Errorf("%w: run %d of %q is held before any start gave it", ErrCorruptRecord, run, id)
	}

	number := []byte(strconv.FormatUint(run, 10))
	ops = append(ops, set(runsKey, number))
	if lapsed != "" {
		ops = append(ops, del(lapsed))
	}
	switch {
	case until.After(now):
		window := q.keys.started(until, id)
		ops = append(ops, set(window, number), set(q.keys.start(id), []byte(window)))
	case lapsed != "":
		ops = append(ops, del(q.keys.start(id)))
	}
	return q.commit(ops, int64(len(data)))
}

// started says whether a start of id at now is the run an earlier start began: its
// pointer names a window still open. A closed window's key is returned for the start
// that takes its place to drop. A pointer naming a key the queue cannot read holds,
// as an index naming one holds its item.
func (q *Queue) started(id string, now time.Time) (live bool, lapsed string) {
	raw, exists := q.group.store.Get(q.keys.start(id))
	if !exists {
		return false, ""
	}
	key := string(raw)
	window, err := q.keys.parse(key)
	if err != nil || window.state != startedSegment || window.name != escape(id) || window.at.After(now) {
		return true, ""
	}
	return false, key
}

// nextRun is the number the next start takes: one past the group's counter.
func (q *Queue) nextRun() (uint64, error) {
	raw, exists := q.group.store.Get(runsKey)
	if !exists {
		return 1, nil
	}
	last, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || last == math.MaxUint64 {
		return 0, fmt.Errorf("%w: the run counter %q reads %q", ErrCorruptRecord, runsKey, raw)
	}
	return last + 1, nil
}
