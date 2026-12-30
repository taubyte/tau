package linearizable

import (
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// register is one value, written and read.
type register struct{}

type regIn struct {
	write bool
	value int
}

// regOut is what a read saw; unknown is a write whose outcome was not seen.
type regOut struct {
	value   int
	unknown bool
}

func (register) Init() int { return 0 }

func (register) Step(s int, in regIn, out regOut) (int, bool) {
	if in.write {
		return in.value, true
	}
	return s, out.value == s
}

func write(v int, call, ret int64) Op[regIn, regOut] {
	return Op[regIn, regOut]{In: regIn{write: true, value: v}, Call: call, Return: ret}
}

func read(v int, call, ret int64) Op[regIn, regOut] {
	return Op[regIn, regOut]{In: regIn{}, Out: regOut{value: v}, Call: call, Return: ret}
}

func TestAHistoryIsLinearizableWhenOneOrderExplainsIt(t *testing.T) {
	require.True(t, Check(register{}, []Op[regIn, regOut]{}).Linearizable, "nothing happened")

	r := Check(register{}, []Op[regIn, regOut]{write(1, 1, 2), read(1, 3, 4), write(2, 5, 6), read(2, 7, 8)})
	require.True(t, r.Linearizable)
	require.Equal(t, []int{0, 1, 2, 3}, r.Order)

	// A read overlapping a write may see either side of it.
	for _, seen := range []int{1, 2} {
		r := Check(register{}, []Op[regIn, regOut]{write(1, 1, 2), write(2, 3, 6), read(seen, 4, 5)})
		require.True(t, r.Linearizable, "a read overlapping the write saw %d", seen)
	}

	// The order found may differ from the order the calls were made in.
	r = Check(register{}, []Op[regIn, regOut]{read(1, 1, 10), write(1, 2, 3)})
	require.True(t, r.Linearizable)
	require.Equal(t, []int{1, 0}, r.Order)

	// Calls that touch, one returning as the other is made, are concurrent.
	require.True(t, Check(register{}, []Op[regIn, regOut]{read(1, 1, 5), write(1, 5, 6)}).Linearizable)
}

func TestAReadOfWhatWasOverwrittenIsNotLinearizable(t *testing.T) {
	h := []Op[regIn, regOut]{write(1, 1, 2), write(2, 3, 4), read(1, 5, 6)}
	r := Check(register{}, h)
	require.False(t, r.Linearizable)
	require.Equal(t, []int{0, 1}, r.Order, "the longest order found explains both writes and not the read")

	// Nor is a value nothing wrote.
	require.False(t, Check(register{}, []Op[regIn, regOut]{read(7, 1, 2)}).Linearizable)
}

// A write whose outcome was never seen may have taken effect, or not.
func TestALostCallMayHaveTakenEffectOrNot(t *testing.T) {
	var h History[regIn, regOut]
	h.Call(regIn{write: true, value: 1}).Return(regOut{})
	lost := h.Call(regIn{write: true, value: 2})
	h.Call(regIn{}).Return(regOut{value: 1})
	lost.Lost(regOut{unknown: true})
	h.Call(regIn{}).Return(regOut{value: 2})
	ops := h.Ops()
	require.Len(t, ops, 4)
	require.Equal(t, Never, ops[2].Return)
	require.True(t, Check(register{}, ops).Linearizable)

	// It may not take effect twice, though: once a later write landed, the lost one
	// can only have come before it or after every read.
	h2 := []Op[regIn, regOut]{
		{In: regIn{write: true, value: 2}, Out: regOut{unknown: true}, Call: 1, Return: Never},
		write(3, 2, 3), read(2, 4, 5), read(3, 6, 7),
	}
	require.False(t, Check(register{}, h2).Linearizable)
}

// possible is a register whose state is every value it may hold, one bit each.
type possible struct{}

func (possible) Init() uint64 { return 1 }

func (possible) Step(s uint64, in regIn, out regOut) (uint64, bool) {
	switch {
	case in.write && out.unknown:
		return s | 1<<in.value, true
	case in.write:
		return 1 << in.value, true
	}
	return 1 << out.value, s&(1<<out.value) != 0
}

func (possible) Join(states ...uint64) uint64 {
	var all uint64
	for _, s := range states {
		all |= s
	}
	return all
}

func TestCheckingSetsOfCallsAgreesWithCheckingOrders(t *testing.T) {
	histories := [][]Op[regIn, regOut]{
		{},
		{write(1, 1, 2), read(1, 3, 4), write(2, 5, 6), read(2, 7, 8)},
		{write(1, 1, 2), write(2, 3, 6), read(1, 4, 5)},
		{write(1, 1, 2), write(2, 3, 6), read(2, 4, 5)},
		{read(1, 1, 10), write(1, 2, 3)},
		{read(1, 1, 5), write(1, 5, 6)},
		{write(1, 1, 2), write(2, 3, 4), read(1, 5, 6)},
		{read(7, 1, 2)},
		{write(1, 1, 4), write(2, 2, 3), read(2, 5, 6), read(1, 7, 8)},
		{
			{In: regIn{write: true, value: 2}, Out: regOut{unknown: true}, Call: 1, Return: Never},
			write(3, 2, 3), read(2, 4, 5), read(3, 6, 7),
		},
	}
	for seed := range uint64(20) {
		histories = append(histories, run(seed, &guarded{}, 4, 10), run(seed, &guarded{stale: true}, 4, 10))
	}
	for i, h := range histories {
		whole, sets := Check(register{}, h), CheckJoining(possible{}, h)
		require.Equal(t, whole.Linearizable, sets.Linearizable, "history %d", i)
		if !sets.Linearizable {
			require.LessOrEqual(t, len(sets.Order), len(h))
		}
	}
}

// The largest set of calls explained is what CheckJoining answers a history no
// order explains with.
func TestCheckingSetsOfCallsSaysHowFarItGot(t *testing.T) {
	r := CheckJoining(possible{}, []Op[regIn, regOut]{write(1, 1, 2), write(2, 3, 4), read(1, 5, 6)})
	require.False(t, r.Linearizable)
	require.Equal(t, []int{0, 1}, r.Order)
	require.Nil(t, CheckJoining(possible{}, []Op[regIn, regOut]{write(1, 1, 2)}).Order)
}

// registers is a register per key.
type registers struct{ register }

type keyIn struct {
	key string
	regIn
}

func (registers) Step(s int, in keyIn, out regOut) (int, bool) {
	return register{}.Step(s, in.regIn, out)
}
func (registers) Key(in keyIn) string { return in.key }

func TestEachKeyIsCheckedOnItsOwn(t *testing.T) {
	op := func(key string, o Op[regIn, regOut]) Op[keyIn, regOut] {
		return Op[keyIn, regOut]{In: keyIn{key: key, regIn: o.In}, Out: o.Out, Call: o.Call, Return: o.Return}
	}
	h := []Op[keyIn, regOut]{
		op("a", write(1, 1, 2)),
		op("b", write(5, 3, 4)),
		op("a", read(1, 5, 6)),
		op("b", write(6, 7, 8)),
		op("b", read(5, 9, 10)),
	}
	failed := CheckKeyed(registers{}, h)
	require.Len(t, failed, 1)
	require.Equal(t, "b", failed[0].Key)
	require.False(t, failed[0].Linearizable)
	require.Equal(t, []int{1, 3}, failed[0].Order, "indices of the whole history")

	require.Empty(t, CheckKeyed(registers{}, h[:4]))
}

// guarded is a register a mutex keeps linearizable; stale is one that serves
// readers a copy refreshed only now and then.
type guarded struct {
	mu    sync.Mutex
	value int
	copy  int
	stale bool
	reads int
}

func (g *guarded) write(v int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.value = v
}

func (g *guarded) read() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stale {
		return g.value
	}
	g.reads++
	if g.reads%3 == 0 {
		g.copy = g.value
	}
	return g.copy
}

// run is clients calling g at once, recorded.
func run(seed uint64, g *guarded, clients, calls int) []Op[regIn, regOut] {
	var h History[regIn, regOut]
	var wg sync.WaitGroup
	for c := range clients {
		r := rand.New(rand.NewPCG(seed, uint64(c)))
		wg.Go(func() {
			for i := range calls {
				if r.IntN(2) == 0 {
					v := c*calls + i + 1
					call := h.Call(regIn{write: true, value: v})
					g.write(v)
					call.Return(regOut{})
					continue
				}
				call := h.Call(regIn{})
				call.Return(regOut{value: g.read()})
			}
		})
	}
	wg.Wait()
	return h.Ops()
}

func TestARecordedHistoryOfARealRegisterIsLinearizable(t *testing.T) {
	for seed := range uint64(20) {
		h := run(seed, &guarded{}, 4, 50)
		require.True(t, Check(register{}, h).Linearizable, "seed %d", seed)
	}
}

func TestARegisterServingAStaleCopyIsCaught(t *testing.T) {
	var h History[regIn, regOut]
	g := &guarded{stale: true}
	for i := range 6 {
		call := h.Call(regIn{write: true, value: i + 1})
		g.write(i + 1)
		call.Return(regOut{})
		read := h.Call(regIn{})
		read.Return(regOut{value: g.read()})
	}
	r := Check(register{}, h.Ops())
	require.False(t, r.Linearizable)
	require.NotEmpty(t, r.Order)
}

func BenchmarkCheck(b *testing.B) {
	for _, clients := range []int{2, 4, 8} {
		h := run(1, &guarded{}, clients, 400/clients)
		b.Run(strconv.Itoa(clients)+"clients", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if !Check(register{}, h).Linearizable {
					b.Fatal("a real register's history is linearizable")
				}
			}
		})
	}
}

func BenchmarkRecord(b *testing.B) {
	var h History[regIn, regOut]
	b.ReportAllocs()
	for b.Loop() {
		h.Call(regIn{}).Return(regOut{})
	}
}
