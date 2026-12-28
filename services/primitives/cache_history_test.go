package primitives

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/linearizable"
)

// kvIn is one cache call, a Put of value or a Get; or, with moved, the lead moving,
// which the history holds once for every key.
type kvIn struct {
	key   string
	put   bool
	value string
	moved bool
}

// kvOut is what a Get found; unknown is a Put whose outcome was never seen.
type kvOut struct {
	value   string
	found   bool
	unknown bool
}

// held is one key of a cache: its value, when it holds one.
type held struct {
	value string
	ok    bool
}

// leadersMap is a raft cache as cache.go promises it: a map each leadership starts
// empty, which loses nothing until the lead moves. The fixture's hot cache has no
// ttl, and room for every entry this test writes.
type leadersMap struct{}

func (leadersMap) Init() held         { return held{} }
func (leadersMap) Key(in kvIn) string { return in.key }

func (leadersMap) Step(s held, in kvIn, out kvOut) (held, bool) {
	switch {
	case in.moved:
		return held{}, true
	case in.put:
		return held{value: in.value, ok: true}, true
	case out.found:
		return s, s.ok && s.value == out.value
	}
	return s, !s.ok
}

// THE RAFT CACHE IS A LINEARIZABLE MAP EACH LEADERSHIP STARTS EMPTY: clients calling
// either node at once, while the lead moves from one node to the other and back,
// find every value the leadership answering them was given and nothing from one
// before it, the node that wins the lead back included.
func TestARaftCacheIsALinearizableMapEachLeadershipStartsEmpty(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	if s := os.Getenv("PRIMITIVES_SEED"); s != "" {
		parsed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatalf("PRIMITIVES_SEED=%q: %v", s, err)
		}
		seed = parsed
	}
	t.Logf("seed %d: run again with PRIMITIVES_SEED=%d", seed, seed)

	n := newNetwork(t)
	first, second := newCluster(), newCluster()
	a := startingIn(t, n, first)
	b := startingIn(t, n, second)
	second.follow(a.host.ID())
	ctx := t.Context()
	hot := grantFor(hotID)
	nodes := []*harness{a, b}
	keys := []string{"x", "y", "z"}

	const clients, calls = 4, 60
	var (
		h    linearizable.History[kvIn, kvOut]
		made atomic.Int64
		wg   sync.WaitGroup
	)
	for c := range clients {
		r := rand.New(rand.NewPCG(seed, uint64(c)))
		wg.Go(func() {
			for i := range calls {
				via := nodes[r.IntN(len(nodes))].Local()
				key := keys[r.IntN(len(keys))]
				if r.IntN(2) == 0 {
					v := fmt.Sprintf("%d.%d", c, i)
					call := h.Call(kvIn{key: key, put: true, value: v})
					if err := via.CachePut(ctx, hot, key, []byte(v)); err != nil {
						call.Lost(kvOut{unknown: true})
					} else {
						call.Return(kvOut{})
					}
				} else {
					call := h.Call(kvIn{key: key})
					v, err := via.CacheGet(ctx, hot, key)
					switch {
					case err == nil:
						call.Return(kvOut{value: string(v), found: true})
					case errors.Is(err, ErrNoEntry), errors.Is(err, wasmtier.ErrNotFound):
						call.Return(kvOut{})
					}
				}
				made.Add(1)
			}
		})
	}
	// The lead moves while they call: to b a third of the way in, and back to a at
	// two thirds. The old leader stops leading before the new one starts, and the
	// move is a call on every key spanning both.
	move := func(from, to *fakeCluster, toID libp2ppeer.ID) {
		moving := make([]linearizable.Call[kvIn, kvOut], 0, len(keys))
		for _, key := range keys {
			moving = append(moving, h.Call(kvIn{key: key, moved: true}))
		}
		from.follow(toID)
		to.lead()
		for _, call := range moving {
			call.Return(kvOut{})
		}
	}
	wg.Go(func() {
		for made.Load() < clients*calls/3 {
			time.Sleep(time.Millisecond)
		}
		move(first, second, b.host.ID())
		for made.Load() < 2*clients*calls/3 {
			time.Sleep(time.Millisecond)
		}
		move(second, first, a.host.ID())
	})
	wg.Wait()

	ops := h.Ops()
	var puts, lost, found, missed int
	for _, op := range ops {
		switch {
		case op.In.moved:
		case op.In.put && op.Out.unknown:
			lost++
		case op.In.put:
			puts++
		case op.Out.found:
			found++
		default:
			missed++
		}
	}
	t.Logf("%d calls: %d puts, %d lost, %d gets found, %d found nothing", len(ops), puts, lost, found, missed)
	for _, f := range linearizable.CheckKeyed(leadersMap{}, ops) {
		var b strings.Builder
		for _, op := range ops {
			if op.In.key != f.Key {
				continue
			}
			ret := strconv.FormatInt(op.Return, 10)
			if op.Return == linearizable.Never {
				ret = "never"
			}
			switch {
			case op.In.moved:
				fmt.Fprintf(&b, "\n  [%d,%s] the lead moved", op.Call, ret)
			case op.In.put:
				fmt.Fprintf(&b, "\n  [%d,%s] put %s unknown=%t", op.Call, ret, op.In.value, op.Out.unknown)
			case op.Out.found:
				fmt.Fprintf(&b, "\n  [%d,%s] get %s", op.Call, ret, op.Out.value)
			default:
				fmt.Fprintf(&b, "\n  [%d,%s] get none", op.Call, ret)
			}
		}
		t.Errorf("key %s is not linearizable as a map each leadership starts empty (seed %d); the longest order found explains %d of its calls:%s",
			f.Key, seed, len(f.Order), b.String())
	}
}
