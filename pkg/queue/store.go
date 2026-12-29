package queue

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// Store is the part of a replicated key-value cluster this queue needs: a leader, a
// consistent read, a prefix listing, and a multi-key write that is one log entry.
// raft.Cluster and raft.MockCluster satisfy it. Batch must be atomic.
type Store interface {
	// Get reads a key from local committed state.
	Get(key string) ([]byte, bool)

	// Keys lists every key with the given prefix, in no particular order. A scan
	// that fails partway is an error, never the keys read before it.
	Keys(prefix string) ([]string, error)

	// Batch atomically applies the operations as a single replicated entry.
	// It returns raft.ErrNotLeader off the leader.
	Batch(ops []raft.BatchOp, timeout time.Duration) error

	// Barrier blocks until everything committed before it is applied locally.
	Barrier(timeout time.Duration) error

	// IsLeader reports whether this node may write.
	IsLeader() bool
}

// The key layout. This is the only file that builds a key.
//
//	queue/<name>/ready/<deliverable-at>/<item>   an item waiting to be delivered
//	queue/<name>/claimed/<deadline>/<item>       an item a consumer holds
//	queue/<name>/done/<forget-at>/<item>         an acked item the queue still holds
//	queue/<name>/index/<item>                    -> the key above that holds it
//	queue/<name>/started/<until>/<id>            -> the run a start of id is until then
//	queue/<name>/start/<id>                      -> the started key above
//	queue/<name>/held                            -> the bytes its items hold
//	queue/runs                                   -> the last run any start was given
//
// <item> is <id> for an item of no run and <id>/<run> for one of a run, so two runs
// of one id are two items. <name> and <id> are escaped, so neither can contain a '/'
// or forge a segment. The counter has two segments and every key of a queue three or
// more, so no queue's key is the counter, a queue named runs included. A time and a run are
// fixed-width decimal, so a lexical sort of a prefix listing is a chronological one:
// the first ready key is the next item due, and the claimed, done and started scans
// can stop at the first time in the future. A run is never zero in a key.
const (
	rootSegment    = "queue"
	readySegment   = "ready"
	claimedSegment = "claimed"
	doneSegment    = "done"
	indexSegment   = "index"
	startedSegment = "started"
	startSegment   = "start"
	heldSegment    = "held"

	stampWidth = 20

	runsKey = rootSegment + "/runs"
)

type keyspace struct {
	prefix string // "queue/<escaped name>/"
}

func newKeyspace(name string) keyspace {
	return keyspace{prefix: rootSegment + "/" + escape(name) + "/"}
}

func (k keyspace) readyPrefix() string   { return k.under(readySegment) }
func (k keyspace) claimedPrefix() string { return k.under(claimedSegment) }
func (k keyspace) donePrefix() string    { return k.under(doneSegment) }

func (k keyspace) under(segment string) string { return k.prefix + segment + "/" }

func (k keyspace) ready(at time.Time, id string, run uint64) string {
	return k.timed(readySegment, at, item(id, run))
}

func (k keyspace) claimed(deadline time.Time, id string, run uint64) string {
	return k.timed(claimedSegment, deadline, item(id, run))
}

func (k keyspace) done(forgetAt time.Time, id string, run uint64) string {
	return k.timed(doneSegment, forgetAt, item(id, run))
}

func (k keyspace) started(until time.Time, id string) string {
	return k.timed(startedSegment, until, escape(id))
}

func (k keyspace) timed(state string, at time.Time, name string) string {
	t := stampDigits(at)
	return k.prefix + state + "/" + string(t[:]) + "/" + name
}

func (k keyspace) held() string { return k.prefix + heldSegment }

func (k keyspace) index(id string, run uint64) string {
	return k.pointer(indexSegment, item(id, run))
}

func (k keyspace) start(id string) string {
	return k.pointer(startSegment, escape(id))
}

// pointer is the key under segment that points at what name names: the index of
// an item, or the start of an id, as a parsed key's name spells either.
func (k keyspace) pointer(segment, name string) string {
	return k.prefix + segment + "/" + name
}

// item is an item's name in a key: its escaped id, and its run for one of a run.
func item(id string, run uint64) string {
	if run == 0 {
		return escape(id)
	}
	return escape(id) + "/" + runDigits(run)
}

func runDigits(run uint64) string {
	var d [stampWidth]byte
	for i := len(d) - 1; i >= 0; i-- {
		d[i] = byte('0' + run%10)
		run /= 10
	}
	return string(d[:])
}

// stateKey is a parsed ready, claimed, done or started key. name is what follows its
// time: the item for the first three, the id for a started key.
type stateKey struct {
	state string
	at    time.Time
	name  string
}

// parse reads a key this queue wrote. A key under this queue's prefix that it
// did not write is a fault somewhere else, so it is reported rather than
// skipped: skipping it would leave an item that is invisible and never expires.
func (k keyspace) parse(key string) (stateKey, error) {
	rest, ok := strings.CutPrefix(key, k.prefix)
	if !ok {
		return stateKey{}, fmt.Errorf("%w: %q is not under %q", ErrForeignKey, key, k.prefix)
	}
	state, rest, _ := strings.Cut(rest, "/")
	at, name, ok := strings.Cut(rest, "/")
	if !ok || !named(state, name) {
		return stateKey{}, fmt.Errorf("%w: %q", ErrForeignKey, key)
	}
	if len(at) != stampWidth {
		return stateKey{}, fmt.Errorf("%w: %q has a malformed timestamp", ErrForeignKey, key)
	}
	nanos, err := strconv.ParseInt(at, 10, 64)
	if err != nil || nanos < 0 {
		return stateKey{}, fmt.Errorf("%w: %q has a malformed timestamp", ErrForeignKey, key)
	}
	return stateKey{state: state, at: time.Unix(0, nanos), name: name}, nil
}

// named says whether name is what a key in state carries after its time: an item, or
// for a started key an id. A run is its one spelling, so one item has one key.
func named(state, name string) bool {
	id, run, ofRun := strings.Cut(name, "/")
	switch state {
	case readySegment, claimedSegment, doneSegment:
	case startedSegment:
		return id != "" && !ofRun
	default:
		return false
	}
	if id == "" {
		return false
	}
	if !ofRun {
		return true
	}
	n, err := strconv.ParseUint(run, 10, 64)
	return err == nil && n > 0 && len(run) == stampWidth
}

// stamp encodes a time as a fixed-width decimal so that lexical order is
// chronological order. Times before the epoch clamp to it; a queue whose clock
// reports 1969 has a worse problem than ordering.
func stamp(t time.Time) string {
	d := stampDigits(t)
	return string(d[:])
}

func stampDigits(t time.Time) [stampWidth]byte {
	nanos := t.UnixNano()
	if nanos < 0 {
		nanos = 0
	}
	var d [stampWidth]byte
	for i := len(d) - 1; i >= 0; i-- {
		d[i] = byte('0' + nanos%10)
		nanos /= 10
	}
	return d
}

const hexDigits = "0123456789ABCDEF"

// escape turns an arbitrary string into one key segment. Everything outside
// [A-Za-z0-9_-] becomes %XX, which means the result can never contain '/',
// never be "." or "..", and never be empty for a non-empty input — the three
// ways a segment can be eaten by a path cleaner. '%' escapes itself, so the
// encoding is injective and two ids can never share a key.
func escape(s string) string {
	if !needsEscape(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

func needsEscape(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return true
		}
	}
	return false
}

func set(key string, value []byte) raft.BatchOp {
	return raft.BatchOp{Set: &raft.SetCommand{Key: key, Value: value}}
}

func del(key string) raft.BatchOp {
	return raft.BatchOp{Delete: &raft.DeleteCommand{Key: key}}
}
