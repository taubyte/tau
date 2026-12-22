package jobs

import (
	"sync"

	manifests "github.com/taubyte/tau/services/manifests/client"
)

// output.go is what a run left behind, as plm files it. A run's log and artifacts
// are its builder's to keep (services/builder): the builder puts each artifact in
// the storage service as it is built and its log once plm seals it, and only the
// cids come back, to reach a record from the settling section. A configuration
// push's compiled deployment comes back whole, for plm to publish.

// assetRef is which artifact a cid is, kept as a pair so the settling section
// composes the key from two fields rather than parsing a string.
type assetRef struct {
	environment string
	resource    string
}

// produced is what one run left behind: its log's cid and one cid per resource,
// with its own attempt, since the record re-read after the build may carry
// another.
type produced struct {
	attempt uint32
	logCID  string
	assets  map[assetRef]string
	// deployment is what a configuration push compiled, which a success publishes.
	// It is never filed on the record: manifests keeps it.
	deployment *manifests.Publication
	// children is the environment jobs a plan enqueued.
	children []string
}

// notice is a ring a waiter can wait on without a timer: wait hands out the channel
// the next ring closes, closed already when a ring came while nobody waited.
type notice struct {
	mu   sync.Mutex
	ch   chan struct{}
	rung bool
}

func (n *notice) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.ch = make(chan struct{})
		// A RING WITH NOBODY WAITING is the next waiter's, or it is lost to a waiter
		// that asked a moment too late.
		if n.rung {
			n.rung = false
			close(n.ch)
			ch := n.ch
			n.ch = nil
			return ch
		}
	}
	return n.ch
}

func (n *notice) ring() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.ch == nil {
		n.rung = true
		return
	}
	close(n.ch)
	n.ch = nil
}
