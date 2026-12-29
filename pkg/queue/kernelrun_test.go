package queue

import (
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"
)

// A queue and its dead letter driven by calls a seed chooses, under every fault the
// store can show (a lost leadership, a refused write, a write that lands with its
// answer lost, a listing that fails), with bursts of concurrent callers, then
// drained. The kernel judges every write and every answer; the run only drives, and
// fails if it never drove an item along one of the moves the kernel judges.
func TestTheKernelHoldsOverARandomRun(t *testing.T) {
	moves := map[move]int{}
	for seed := range uint64(64) {
		t.Run(strconv.FormatUint(seed, 10), func(t *testing.T) {
			r := newRandomRun(t, seed)
			for i := range 600 {
				if i%150 == 149 {
					r.burst()
				}
				r.step()
			}
			r.drain(t)
			for m, n := range r.kernel.moves {
				moves[m] += n
			}
		})
	}
	for _, m := range []move{movePushed, moveFell, moveClaimed, moveReturned, moveAcked, moveBuried, moveRemoved, moveExpired, moveRetired, moveRemembered, moveForgotten, moveStarted, moveRepeat, moveClosed} {
		if moves[m] == 0 {
			t.Errorf("no item was ever %s", m)
		}
	}
	t.Logf("moves judged: %v", moves)
}

var errFault = errors.New("the store failed")

// randomRun is the state a run drives with: its queues and every delivery answered,
// stale ones kept to be settled late.
type randomRun struct {
	*harness
	dead       *watched
	rng        *rand.Rand
	deliveries []delivered
}

type delivered struct {
	q *watched
	d Delivery
}

func newRandomRun(t *testing.T, seed uint64) *randomRun {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	cfg := Config{
		MaxAttempts:       uint32(1 + rng.IntN(3)),
		VisibilityTimeout: time.Duration(1+rng.IntN(5)) * time.Second,
		Delay:             time.Duration(rng.IntN(3)) * time.Second,
		RetryInterval:     time.Duration(rng.IntN(2)) * time.Second,
		RetryFactor:       2,
	}
	if rng.IntN(2) == 0 {
		cfg.MaxBytes = 24
	}
	h := newHarness(t, cfg)
	return &randomRun{harness: h, dead: h.deadLetter(t), rng: rng}
}

func (r *randomRun) id() string {
	return string(rune('a' + r.rng.IntN(8)))
}

func (r *randomRun) payload() []byte {
	return []byte("payload"[:r.rng.IntN(6)])
}

// item is a push of id, to be remembered past its ack half the time, for up to
// a few seconds.
func (r *randomRun) item() Item {
	it := Item{ID: r.id(), Data: r.payload()}
	if r.rng.IntN(2) == 0 {
		it.Remember = r.clock.now().Add(time.Duration(r.rng.IntN(6000)) * time.Millisecond)
	}
	return it
}

// until is the end of a start's window: a few seconds ahead, or now or none.
func (r *randomRun) until() time.Time {
	switch r.rng.IntN(6) {
	case 0:
		return time.Time{}
	case 1:
		return r.clock.now()
	}
	return r.clock.now().Add(time.Duration(r.rng.IntN(6000)) * time.Millisecond)
}

// handOn is a push of a delivery's id and run, as a consumer handing it on makes.
func (r *randomRun) handOn() {
	if len(r.deliveries) == 0 {
		return
	}
	got := r.deliveries[r.rng.IntN(len(r.deliveries))].d
	it := r.item()
	it.ID, it.Run = got.ID, got.Run
	r.either().PushWith([]Item{it})
}

func (r *randomRun) either() *watched {
	if r.rng.IntN(5) == 0 {
		return r.dead
	}
	return r.watched
}

func (r *randomRun) step() {
	switch n := r.rng.IntN(110); {
	case n < 20:
		if r.rng.IntN(10) == 0 {
			r.PushWith([]Item{r.item(), r.item()})
		} else {
			r.PushWith([]Item{r.item()})
		}
	case n < 38:
		q := r.either()
		if d, err := q.Claim(); err == nil {
			r.deliveries = append(r.deliveries, delivered{q, d})
		}
	case n < 52:
		if len(r.deliveries) > 0 {
			got := r.deliveries[r.rng.IntN(len(r.deliveries))]
			got.q.Ack(got.d)
		}
	case n < 62:
		if len(r.deliveries) > 0 {
			got := r.deliveries[r.rng.IntN(len(r.deliveries))]
			got.q.Nack(got.d)
		}
	case n < 67:
		r.either().Remove(r.id())
	case n < 72:
		r.either().Sweep()
	case n < 75:
		r.either().Expire(time.Duration(r.rng.IntN(4))*time.Second, int64(r.rng.IntN(12)))
	case n < 78:
		r.Retire(time.Duration(r.rng.IntN(4)) * time.Second)
	case n < 92:
		r.clock.advance(time.Duration(r.rng.IntN(3000)) * time.Millisecond)
	case n < 100:
		r.fault()
	case n < 106:
		r.either().Start(r.id(), r.payload(), r.until())
	default:
		r.handOn()
	}
}

func (r *randomRun) fault() {
	on := r.rng.IntN(2) == 0
	var err error
	if on {
		err = errFault
	}
	switch r.rng.IntN(4) {
	case 0:
		if on {
			r.store.stepDown()
		} else {
			r.store.lead()
		}
	case 1:
		r.store.failBatches(err)
	case 2:
		r.store.loseAnswers(err)
	case 3:
		r.store.failKeys(err)
	}
}

func (r *randomRun) heal() {
	r.store.lead()
	r.store.failBatches(nil)
	r.store.loseAnswers(nil)
	r.store.failKeys(nil)
}

// burst runs callers side by side on the main queue, each pushing, claiming and
// settling what it claimed, with the clock still.
func (r *randomRun) burst() {
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	for c := range 4 {
		rng := rand.New(rand.NewPCG(r.rng.Uint64(), uint64(c)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			var mine []delivered
			for range 25 {
				switch n := rng.IntN(11); {
				case n == 10:
					r.Start(string(rune('a'+rng.IntN(8))), []byte("start"[:rng.IntN(5)]), r.clock.now().Add(time.Duration(rng.IntN(6000))*time.Millisecond))
				case n < 4:
					it := Item{ID: string(rune('a' + rng.IntN(8))), Data: []byte("burst"[:rng.IntN(5)])}
					if rng.IntN(2) == 0 {
						it.Remember = r.clock.now().Add(time.Duration(rng.IntN(6000)) * time.Millisecond)
					}
					r.PushWith([]Item{it})
				case n < 7:
					if d, err := r.Claim(); err == nil {
						mine = append(mine, delivered{r.watched, d})
					}
				case len(mine) > 0 && n < 9:
					r.Ack(mine[rng.IntN(len(mine))].d)
				case len(mine) > 0:
					r.Nack(mine[rng.IntN(len(mine))].d)
				}
			}
			mu.Lock()
			r.deliveries = append(r.deliveries, mine...)
			mu.Unlock()
		}()
	}
	wg.Wait()
}

// drain heals the store and settles everything both queues hold, an hour at a time
// so every delay and backoff runs out.
func (r *randomRun) drain(t *testing.T) {
	r.heal()
	for range 50 {
		r.clock.advance(time.Hour)
		for _, q := range []*watched{r.watched, r.dead} {
			if err := q.Sweep(); err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			for {
				d, err := q.Claim()
				if errors.Is(err, ErrNoItem) {
					break
				}
				if err != nil {
					t.Fatalf("Claim: %v", err)
				}
				if err := q.Ack(d); err != nil {
					t.Fatalf("Ack: %v", err)
				}
			}
		}
		ready, claimed := depthOf(t, r)
		deadReady, deadClaimed := depthOf(t, r.dead)
		if ready+claimed+deadReady+deadClaimed == 0 {
			return
		}
	}
	t.Fatal("the queues still hold items after fifty hours of draining")
}
