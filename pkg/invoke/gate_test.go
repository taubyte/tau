package invoke

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAGateNeverLetsMoreInThanItHasTokens(t *testing.T) {
	const tokens = 3
	g := newGate(tokens)
	var inside, most atomic.Int64
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				if !g.take() {
					continue
				}
				n := inside.Add(1)
				for {
					seen := most.Load()
					if n <= seen || most.CompareAndSwap(seen, n) {
						break
					}
				}
				inside.Add(-1)
				g.leave()
			}
		}()
	}
	wg.Wait()
	require.LessOrEqual(t, most.Load(), int64(tokens))
	require.Equal(t, int64(tokens), g.free.Load(), "every token came back")
}

// A FULL GATE REFUSES at once, and a token given back is the next caller's.
func TestAFullGateRefusesUntilATokenComesBack(t *testing.T) {
	g := newGate(2)
	require.True(t, g.take())
	require.True(t, g.take())
	require.False(t, g.take(), "a caller finding no token is refused, not queued")
	require.Equal(t, int64(0), g.free.Load(), "and a refusal takes nothing")

	g.leave()
	require.True(t, g.take(), "the token given back is there for the next caller")
	g.leave()
	g.leave()
	require.Equal(t, int64(2), g.free.Load())
}

func TestAnUncontendedGateAllocatesNothing(t *testing.T) {
	g := newGate(1)
	require.Zero(t, testing.AllocsPerRun(100, func() {
		if g.take() {
			g.leave()
		}
	}))
}
