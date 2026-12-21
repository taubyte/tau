package primitives

import (
	"errors"
	"fmt"
)

// The refusals a caller can be answered with are the client's, with the table turning
// them into statuses and back; these are the service's own, refused at construction.

var (
	// ErrNoHost is a service with nothing to answer on.
	ErrNoHost = errors.New("primitives: no host to answer on")

	// ErrNoConsensus is a service composed with no way to open a raft group.
	// Both of this kind's types are decisions about who writes next, so a node
	// that cannot hold an election can serve neither.
	ErrNoConsensus = errors.New("primitives: nothing to open a consensus group in")

	// ErrNoRecords is a service composed with nowhere to keep a log's records.
	// A queue would still work; saying so at construction is better than
	// answering half the calls.
	ErrNoRecords = errors.New("primitives: nothing to keep log records in")
)

// tooLarge names the ceiling that was crossed, so the answer is actionable
// rather than only a refusal.
func tooLarge(what string, got, ceiling int) error {
	return fmt.Errorf("%w: %s is %d bytes and the ceiling is %d", ErrTooLarge, what, got, ceiling)
}
