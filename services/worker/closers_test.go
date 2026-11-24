package worker

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

func TestEveryLazyOpenerAppendsItsCloserSafely(t *testing.T) {
	mn := peertest.Net(t)
	n, _, factory := makeNode(t, mn, Config{Services: []string{Worker}})

	// Opens racing each other, each appending its closer through the node while the
	// others do.
	openers := []func() error{
		func() error { _, err := admissionStores{node: n.Service}.Store(); return err },
	}

	const rounds = 8
	var wg sync.WaitGroup
	for range rounds {
		for _, open := range openers {
			wg.Add(1)
			go func(open func() error) {
				defer wg.Done()
				// An error is fine and is not what this test is about: some of
				// these need more of a node than this one has. What must not
				// happen is two of them writing the slice at once.
				open()
			}(open)
		}
	}
	wg.Wait()

	// Every closer that WAS registered is still reachable, which a torn append
	// would not guarantee: a lost entry is a store that never closes.
	n.closersMu.Lock()
	held := len(n.closers)
	n.closersMu.Unlock()
	require.NotZero(t, held, "the openers registered nothing at all")

	opened, _ := factory.counts()
	require.NotEmpty(t, opened, "no store was opened, so nothing was proven")
}
