package invoke

import "sync/atomic"

// gate is a counting semaphore whose way in and out is one atomic each. The pool
// passes one on every call; a channel used as one locks on both sides, and on eight
// cores that lock held a group to one core's throughput.
//
// A caller finding no token is refused, not queued: a worker with no room says so,
// and the caller takes the call to another worker rather than waiting on this one.
type gate struct{ free atomic.Int64 }

func newGate(tokens int) *gate {
	g := &gate{}
	g.free.Store(int64(tokens))
	return g
}

// take takes a token, and reports whether there was one.
func (g *gate) take() bool {
	for {
		n := g.free.Load()
		if n <= 0 {
			return false
		}
		if g.free.CompareAndSwap(n, n-1) {
			return true
		}
	}
}

// leave gives a token back.
func (g *gate) leave() { g.free.Add(1) }
