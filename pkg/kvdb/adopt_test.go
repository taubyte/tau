package kvdb

import (
	"testing"
	"time"
)

// A replica with no heads adopts the ones it hears, but only between merges: a
// head heard while a merge runs waits for it, and is not adopted if the merge
// covered it.
func TestAHeardHeadIsAdoptedBetweenMergesAndNotIfOneCoveredIt(t *testing.T) {
	replicas, dagsyncs, done := makeNReplicasSeparateStores(t, 3, noAutoCompact())
	defer done()
	a, b, c := replicas[0], replicas[1], replicas[2]
	ctx := t.Context()
	put(t, a, "/k", "v")
	hs, _ := a.heads.List()
	head := hs[0]
	heard := []Head{{Cid: head.Cid}}

	b.adoptHeads(ctx, heard)
	if got := onlyHead(t, b); got != head.Cid {
		t.Fatalf("b adopted %s, not the head it heard, %s", got, head.Cid)
	}

	from(dagsyncs, 2, 0)
	c.mu.Lock()
	adopted := make(chan struct{})
	go func() {
		defer close(adopted)
		c.adoptHeads(ctx, heard)
	}()
	// Long enough for an adoption that did not wait for the lock to land.
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if c.heads.Len() != 0 {
			c.mu.Unlock()
			t.Fatal("c adopted a head while a merge held its lock")
		}
	}
	// What runs under the lock meanwhile covers the head, as a merge of its
	// snapshot would.
	covering := newCausalContext()
	covering.add(head.Dot, 0, head.At, head.At+head.TTL)
	c.setContext(covering)
	c.mu.Unlock()
	<-adopted
	if n := c.heads.Len(); n != 0 {
		t.Fatalf("c adopted %d heads a merge had covered while it waited", n)
	}
}
