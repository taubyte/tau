package storage

import (
	"fmt"
	"time"
)

// Three collections, separate on purpose, each dropping a reference this node holds
// and each behind its own gates:
//
//	SUPERSEDED  a later version of the name replaced this one, and its bucket keeps
//	            no versions it replaced.
//	ABANDONED   a write that never became a version: no index holder has its row.
//	MISPLACED   the bytes are wanted, but placement no longer puts them here.
//
// Superseded: as many index holders as a write is acknowledged on hold the version's
// row and a newer one, and none says the version is kept (collect.go); then the grace
// window, timed from this node's first such answer (refs.go). Rows are never removed,
// so a version once superseded stays superseded, and a holder that is behind says
// nothing rather than something wrong.
//
// Abandoned: every holder placement names answers and none holds the row, in two
// passes at least the grace window apart. A holder that has not merged the row yet
// answers the same, and has had the window to merge it.
//
// Misplaced: every holder placement names proved it holds the root (probe.go) and
// took every reference this node has to it (repair.go), or this node holds no copy
// to prove theirs against and its references were all it had to give.
//
// Dropping a reference unpins its root. The node's collector deletes what no pin, of
// this service or another, keeps.

// Purpose is why a reference is dropped, selecting which gates apply.
type Purpose int

const (
	// Superseded is a version a later one replaced, in a bucket that keeps no
	// versions it replaced.
	Superseded Purpose = iota
	// Abandoned is a write that never became a version.
	Abandoned
	// Misplaced is bytes wanted elsewhere: placement no longer puts them here.
	Misplaced
)

func (p Purpose) String() string {
	switch p {
	case Superseded:
		return "superseded"
	case Abandoned:
		return "abandoned"
	case Misplaced:
		return "misplaced"
	default:
		return fmt.Sprintf("purpose(%d)", int(p))
	}
}

// Gates is the evidence a drop rests on: all measured by this node, nothing a peer
// said about itself.
type Gates struct {
	// SupersededAt is when this node first had as many index holders as a write
	// is acknowledged on answer that they hold a newer row than the version's,
	// none of them saying it is kept. The zero time is never.
	SupersededAt time.Time

	// AbsentAt is when this node first had every holder placement names answer
	// that it holds no row of the version. The zero time is never.
	AbsentAt time.Time

	// AbsentNow is every holder placement names answering, this pass, that it
	// holds no row of the version.
	AbsentNow bool

	// ProvenHolders is how many of the holders placement names passed a
	// possession probe. Nothing sets it from a claim; there is no such door.
	ProvenHolders int

	// Handed is every holder placement names having taken every reference this
	// node has to the root.
	Handed bool

	// Bare is this node holding no copy of the root to prove theirs against.
	Bare bool
}

// Open reports whether every gate for this purpose is open, naming the first that is
// not. holders is how many holders placement names for the root, which a misplaced
// copy needs every one of.
func (g Gates) Open(p Purpose, now time.Time, grace time.Duration, holders int) error {
	switch p {
	case Superseded:
		if g.SupersededAt.IsZero() {
			return fmt.Errorf("%w: %s: no barrier of index holders has said a newer version exists", ErrGateClosed, p)
		}
		if elapsed := now.Sub(g.SupersededAt); elapsed < grace {
			return fmt.Errorf("%w: %s: found %s ago, grace is %s", ErrGateClosed, p, elapsed, grace)
		}
	case Abandoned:
		if g.AbsentAt.IsZero() || !g.AbsentNow {
			return fmt.Errorf("%w: %s: an index holder holds its row, or did not answer", ErrGateClosed, p)
		}
		if elapsed := now.Sub(g.AbsentAt); elapsed < grace {
			return fmt.Errorf("%w: %s: first found absent %s ago, grace is %s", ErrGateClosed, p, elapsed, grace)
		}
	case Misplaced:
		if holders < 1 {
			return fmt.Errorf("%w: %s: placement names no holder to leave it to", ErrGateClosed, p)
		}
		if !g.Handed {
			return fmt.Errorf("%w: %s: a holder has not taken every reference this node has", ErrGateClosed, p)
		}
		if !g.Bare && g.ProvenHolders < holders {
			return fmt.Errorf("%w: %s: %d of %d holders proved possession", ErrGateClosed, p, g.ProvenHolders, holders)
		}
	default:
		return fmt.Errorf("%w: unknown %s", ErrGateClosed, p)
	}
	return nil
}
