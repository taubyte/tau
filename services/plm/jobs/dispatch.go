package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/pkg/queue"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// The builders a plm node hands runs to. The node leading the queue claims a job
// for each builder discovery names that holds none of its runs, and hands it over
// the builder's own protocol (pkg/proto/tau/builder/v1): Plan or Build, then Seal once
// the job is settled. A builder that cannot be reached or turns the run down costs
// the run, not the build: it is abandoned, its claim lapses, and the queue hands it
// to another builder.

// errBuilderLost is a run whose builder went away or turned it down. It is not the
// build's failure: the run is abandoned, its claim lapses, and the queue hands the job
// to another builder.
var errBuilderLost = errors.New("build: the builder running it went away")

// errRunCancelled is a run its builder says a cancel stopped.
var errRunCancelled = errors.New("build: the run was cancelled")

// errTurnedAway is a run its builder refused because a cancel for it came first.
// It is cancelled, not abandoned: its delivery is settled at once.
var errTurnedAway = errors.New("build: the run was cancelled before it began")

// Builders is the builders a plm node can hand a run to.
type Builders interface {
	// Peers is every builder there is now.
	Peers() []peer.ID
	// At is the builder id.
	At(id peer.ID) (builderclient.Builder, error)
}

// busy is the builders holding one of this node's runs.
type busy struct {
	mu   sync.Mutex
	held map[peer.ID]bool
	// wake rings when there is something to hand out or someone to hand it to: a job
	// queued, a builder done with one. The claim loop dispatches on it rather than on
	// its next tick.
	wake notice
}

// take is id holding a run from now, false when it holds one already.
func (b *busy) take(id peer.ID) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.held[id] {
		return false
	}
	if b.held == nil {
		b.held = map[peer.ID]bool{}
	}
	b.held[id] = true
	return true
}

// release is id free again, the loop not told: nothing was handed to it.
func (b *busy) release(id peer.ID) {
	b.mu.Lock()
	delete(b.held, id)
	b.mu.Unlock()
}

// give is id done with a run, and the loop told.
func (b *busy) give(id peer.ID) {
	b.release(id)
	b.wake.ring()
}

// dispatch claims a job for every free builder and runs each on its own: a run per
// builder, every write still a section under jobLock, as an rpc goroutine's is. It
// reports whether it handed anything out.
func (s *server) dispatch(ctx context.Context) (bool, error) {
	if s.builders == nil {
		return false, nil
	}
	var handed bool
	for _, id := range s.builders.Peers() {
		if !s.busy.take(id) {
			continue
		}
		d, err := s.work.Claim()
		if err != nil {
			s.busy.release(id)
			if errors.Is(err, queue.ErrNoItem) {
				return handed, nil
			}
			return handed, fmt.Errorf("claim: %w", err)
		}
		handed = true
		s.dispatched.Add(1)
		go s.runOn(ctx, d, id)
	}
	return handed, nil
}

// runOn is one dispatched job, its builder free again once the job has ended. Its
// error is the loop's kind, with nobody to return it to: the next cycle and the
// claim's lapse are the retry. A builder out of reach leaves the delivery to its
// lease, unless the job has ended.
func (s *server) runOn(ctx context.Context, d queue.Delivery, id peer.ID) {
	defer s.dispatched.Done()
	defer s.busy.give(id)
	r, err := s.builders.At(id)
	if err != nil {
		s.dropEnded(d)
		return
	}
	s.run(ctx, d, id, r)
}
