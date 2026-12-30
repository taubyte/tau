package peer

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	netmock "github.com/libp2p/go-libp2p/p2p/net/mock"
)

// A Profile is a named set of faults a mock network injects, so a test can run its
// assertions unchanged on a network worse than a reliable one. Every fault is one a
// libp2p network can produce: a stream is reliable and ordered for as long as it
// lasts, so a fault resets it, refuses or delays its opening, or takes a peer away;
// it never reorders, drops or repeats bytes within it.
type Profile struct {
	Name string
	// Latency is how long a link takes to carry what is written on it, drawn once
	// for each pair of nodes. A stream keeps its order; two streams need not.
	Latency Span
	Faults  []Fault
}

// The profiles a test network can be run under, by name.
var (
	Reliable = Profile{Name: "reliable"}
	// Lossy refuses some streams as a failed dial does, resets some part way, and
	// drops some connections for a moment.
	Lossy = Profile{Name: "lossy", Faults: []Fault{
		Refused{Rate: 0.02},
		Reset{Rate: 0.02, Within: 64},
		Cut{Rate: 0.002, For: Span{Min: 10 * time.Millisecond, Max: 100 * time.Millisecond}},
	}}
	// Slow gives every link a latency and delays every stream's opening.
	Slow = Profile{Name: "slow", Latency: Span{Min: time.Millisecond, Max: 10 * time.Millisecond}, Faults: []Fault{
		Delayed{Rate: 1, For: Span{Max: 10 * time.Millisecond}},
	}}
	// Reordering delays half the streams' openings, so what one node sends on two
	// streams, or two nodes send to a third, arrives in another order than it left.
	Reordering = Profile{Name: "reordering", Latency: Span{Max: 5 * time.Millisecond}, Faults: []Fault{
		Delayed{Rate: 0.5, For: Span{Max: 30 * time.Millisecond}},
	}}
	// Duplicating loses answers after the request they answer ran, which is how a
	// request runs twice over streams that never repeat a byte: its caller sees a
	// failure, and a caller that tries again sends it again.
	Duplicating = Profile{Name: "duplicating", Faults: []Fault{
		LostAnswer{Rate: 0.05, Within: 16},
	}}
	// Partitioned cuts a pair of nodes apart for up to a second at a time.
	Partitioned = Profile{Name: "partitioned", Faults: []Fault{
		Cut{Rate: 0.01, For: Span{Min: 100 * time.Millisecond, Max: time.Second}},
	}}
)

// Profiles is every named profile.
func Profiles() []Profile {
	return []Profile{Reliable, Lossy, Slow, Reordering, Duplicating, Partitioned}
}

// ProfileNamed is the profile called name.
func ProfileNamed(name string) (Profile, error) {
	for _, p := range Profiles() {
		if p.Name == name {
			return p, nil
		}
	}
	names := make([]string, 0, len(Profiles()))
	for _, p := range Profiles() {
		names = append(names, p.Name)
	}
	return Profile{}, fmt.Errorf("no fault profile is called %q: there are %v", name, names)
}

// A Fault is one way the network fails a stream. Each stream is planned as it
// opens, from a draw of its own: a seed replays the same plan for the same stream.
// proto is what the stream is opened for, when the end planning it knows.
type Fault interface {
	plan(r *rand.Rand, dir network.Direction, proto protocol.ID, p *plan)
}

// Span is a duration drawn evenly from Min to Max.
type Span struct {
	Min, Max time.Duration
}

func (s Span) draw(r *rand.Rand) time.Duration {
	if s.Max <= s.Min {
		return s.Min
	}
	return s.Min + time.Duration(r.Int64N(int64(s.Max-s.Min)+1))
}

// Refused fails the opening of a share of the streams a node opens, as a dial that
// fails does: nothing reaches the peer.
type Refused struct {
	Rate float64
}

func (f Refused) plan(r *rand.Rand, dir network.Direction, _ protocol.ID, p *plan) {
	if dir == network.DirOutbound && r.Float64() < f.Rate {
		p.refuse = true
	}
}

// Delayed holds the opening of a share of the streams a node opens.
type Delayed struct {
	Rate float64
	For  Span
}

func (f Delayed) plan(r *rand.Rand, dir network.Direction, _ protocol.ID, p *plan) {
	if dir == network.DirOutbound && r.Float64() < f.Rate {
		p.delay = f.For.draw(r)
	}
}

// Reset resets a share of the streams, on either end, at one of their first Within
// reads and writes. What a reset write held is lost, and so is what a reset read
// had arrived; the peer sees the reset.
type Reset struct {
	Rate   float64
	Within int
}

func (f Reset) plan(r *rand.Rand, _ network.Direction, _ protocol.ID, p *plan) {
	if r.Float64() < f.Rate {
		p.reset = 1 + r.Int32N(int32(max(f.Within, 1)))
	}
}

// LostAnswer resets a share of the streams a node opens at one of their first Within
// reads, after what it reads has arrived: the peer answered, so whatever it was
// asked ran, and the answer is lost.
type LostAnswer struct {
	Rate   float64
	Within int
}

func (f LostAnswer) plan(r *rand.Rand, dir network.Direction, _ protocol.ID, p *plan) {
	if dir == network.DirOutbound && r.Float64() < f.Rate {
		p.lose = 1 + r.Int32N(int32(max(f.Within, 1)))
	}
}

// Cut takes a pair of nodes apart as one of them opens a stream to the other, for a
// span drawn from For: their connections close, neither can dial the other, and
// once it ends they connect again, as a node's peering reconnects its peers.
type Cut struct {
	Rate float64
	For  Span
}

func (f Cut) plan(r *rand.Rand, dir network.Direction, _ protocol.ID, p *plan) {
	if dir == network.DirOutbound && r.Float64() < f.Rate {
		p.cut = max(f.For.draw(r), time.Nanosecond)
	}
}

// plan is what becomes of one stream.
type plan struct {
	refuse bool
	delay  time.Duration
	cut    time.Duration
	// reset is the read or write, counted together from 1, the stream resets on.
	reset int32
	// lose is the read whose arrival the stream resets on.
	lose int32
}

var (
	// ErrRefused is a stream a fault refused to open.
	ErrRefused = errors.New("faults: the stream was refused")
	// ErrCut is a stream between two nodes a fault has cut apart.
	ErrCut = errors.New("faults: the nodes are cut apart")
)

// faulting is a mock network's faults: its profile, its seed, and what the profile
// is doing now.
type faulting struct {
	profile Profile
	seed    uint64

	mu sync.Mutex
	// order is each node's place among the nodes made on the network, which names it
	// in a draw the same way in every run.
	order map[peer.ID]uint64
	// opened counts the streams of each kind, so the n-th is drawn the same way in
	// every run.
	opened map[streamKind]uint64
	// cuts holds each pair that is cut apart, until it is joined again.
	cuts   map[[2]peer.ID]bool
	joins  []*time.Timer
	closed bool
	// struck counts the faults made on each pair's streams.
	struck map[[2]peer.ID]uint64
}

type streamKind struct {
	from, to peer.ID
	proto    protocol.ID
	dir      network.Direction
}

func newFaulting(profile Profile, seed uint64) *faulting {
	return &faulting{
		profile: profile,
		seed:    seed,
		order:   map[peer.ID]uint64{},
		opened:  map[streamKind]uint64{},
		cuts:    map[[2]peer.ID]bool{},
		struck:  map[[2]peer.ID]uint64{},
	}
}

// strike counts a fault made on a stream between a and b.
func (f *faulting) strike(a, b peer.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.struck[pairOf(a, b)]++
}

// Faulted is how many faults the network has made so far on the streams between a
// and b, whichever of them opened them: a stream refused, reset, answered and lost,
// or refused while the two are cut apart. It only grows, so a test whose step needs
// the streams between two nodes carried intact reads it before the step and after.
func (m *Mocknet) Faulted(a, b peer.ID) uint64 {
	if m.faults == nil {
		return 0
	}
	m.faults.mu.Lock()
	defer m.faults.mu.Unlock()
	return m.faults.struck[pairOf(a, b)]
}

func (f *faulting) made(id peer.ID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order[id] = uint64(len(f.order)) + 1
}

// draw is the random source for one decision, named by parts.
func (f *faulting) draw(parts ...uint64) *rand.Rand {
	h := f.seed
	for _, p := range parts {
		h = mix(h ^ p)
	}
	return rand.New(rand.NewPCG(h, mix(h)))
}

// mix is splitmix64's finaliser.
func mix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func hashOf(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

// plan is what becomes of the next stream from one node to another on proto.
func (f *faulting) plan(from, to peer.ID, proto protocol.ID, dir network.Direction) plan {
	kind := streamKind{from: from, to: to, proto: proto, dir: dir}
	f.mu.Lock()
	f.opened[kind]++
	n := f.opened[kind]
	r := f.draw(uint64(dir), f.order[from], f.order[to], hashOf(string(proto)), n)
	f.mu.Unlock()
	var p plan
	for _, fault := range f.profile.Faults {
		fault.plan(r, dir, proto, &p)
	}
	return p
}

// latency is the link between a and b's.
func (f *faulting) latency(a, b peer.ID) time.Duration {
	f.mu.Lock()
	x, y := f.order[a], f.order[b]
	f.mu.Unlock()
	return f.profile.Latency.draw(f.draw(min(x, y), max(x, y)))
}

func pairOf(a, b peer.ID) [2]peer.ID {
	if b < a {
		a, b = b, a
	}
	return [2]peer.ID{a, b}
}

func (f *faulting) isCut(a, b peer.ID) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cuts[pairOf(a, b)]
}

// faulty is a mock node's host on a network with faults: the streams it opens are
// planned before they open.
type faulty struct {
	host.Host
	net *Mocknet
}

func (h faulty) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	return h.net.faults.open(ctx, h.Host, p, pids, mockPartition{h.net})
}

// mockPartition takes a Mocknet's nodes apart by unlinking them.
type mockPartition struct {
	m *Mocknet
}

func (c mockPartition) Cut(a, b peer.ID, d time.Duration) error { return c.m.cut(a, b, d) }

func (c mockPartition) IsCut(a, b peer.ID) bool { return c.m.faults.isCut(a, b) }

// open is a stream h opens to p, planned before it opens: a cut it draws is made
// through by.
func (f *faulting) open(ctx context.Context, h host.Host, p peer.ID, pids []protocol.ID, by Partition) (network.Stream, error) {
	var proto protocol.ID
	if len(pids) > 0 {
		proto = pids[0]
	}
	plan := f.plan(h.ID(), p, proto, network.DirOutbound)
	if plan.cut > 0 {
		if err := by.Cut(h.ID(), p, plan.cut); err != nil {
			return nil, err
		}
	}
	if by.IsCut(h.ID(), p) {
		f.strike(h.ID(), p)
		return nil, fmt.Errorf("%s to %s on %s: %w", h.ID(), p, proto, ErrCut)
	}
	if plan.delay > 0 {
		t := time.NewTimer(plan.delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
	}
	if plan.refuse {
		f.strike(h.ID(), p)
		return nil, fmt.Errorf("%s to %s on %s: %w", h.ID(), p, proto, ErrRefused)
	}
	s, err := h.NewStream(ctx, p, pids...)
	if err != nil {
		return nil, err
	}
	return f.on(plan, s), nil
}

// on is s as p has it: s itself when nothing becomes of it.
func (f *faulting) on(p plan, s network.Stream) network.Stream {
	if p.reset == 0 && p.lose == 0 {
		return s
	}
	return &faultedStream{Stream: s, plan: p, faults: f}
}

// faultedStream is a stream planned to reset. The op it resets on fails as an op on
// a reset libp2p stream does, with network.ErrReset; a mock stream reset by its
// own end fails its reads as a closed pipe.
type faultedStream struct {
	network.Stream
	plan   plan
	faults *faulting
	ops    atomic.Int32
	reads  atomic.Int32
	reset  atomic.Bool
}

func (s *faultedStream) Write(b []byte) (int, error) {
	if s.ops.Add(1) == s.plan.reset {
		return 0, s.fail()
	}
	if s.reset.Load() {
		return 0, network.ErrReset
	}
	return s.Stream.Write(b)
}

func (s *faultedStream) Read(b []byte) (int, error) {
	op := s.ops.Add(1)
	read := s.reads.Add(1)
	if op == s.plan.reset {
		return 0, s.fail()
	}
	if s.reset.Load() {
		return 0, network.ErrReset
	}
	n, err := s.Stream.Read(b)
	if read == s.plan.lose && n > 0 {
		return 0, s.fail()
	}
	return n, err
}

func (s *faultedStream) fail() error {
	s.reset.Store(true)
	s.faults.strike(s.Conn().LocalPeer(), s.Conn().RemotePeer())
	s.Stream.Reset()
	return network.ErrReset
}

// cut takes a and b apart for d, then joins them again. A pair already apart, or
// with a node not made on m, is left as it is.
func (m *Mocknet) cut(a, b peer.ID, d time.Duration) error {
	pair := pairOf(a, b)
	m.mu.Lock()
	_, aOpen := m.nodes[a]
	_, bOpen := m.nodes[b]
	m.faults.mu.Lock()
	cutting := aOpen && bOpen && !m.faults.cuts[pair] && !m.faults.closed
	if cutting {
		m.faults.cuts[pair] = true
		m.faults.joins = append(m.faults.joins, time.AfterFunc(d, func() { m.join(a, b) }))
	}
	m.faults.mu.Unlock()
	var err error
	if cutting {
		err = m.unlinkPairLocked(a, b)
	}
	m.mu.Unlock()
	if !cutting || err != nil {
		return err
	}
	return m.net.DisconnectPeers(a, b)
}

// join ends a cut between a and b: they are linked again and connected, if both
// are still open.
func (m *Mocknet) join(a, b peer.ID) {
	m.mu.Lock()
	m.faults.mu.Lock()
	delete(m.faults.cuts, pairOf(a, b))
	closed := m.faults.closed
	m.faults.mu.Unlock()
	_, aOpen := m.nodes[a]
	_, bOpen := m.nodes[b]
	if closed || !aOpen || !bOpen {
		m.mu.Unlock()
		return
	}
	err := m.linkLocked(a, b)
	m.mu.Unlock()
	if err == nil {
		m.net.ConnectPeers(a, b)
	}
}

// stop ends the faults' timers, once the network closes.
func (f *faulting) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, t := range f.joins {
		t.Stop()
	}
	f.joins = nil
}

func (m *Mocknet) unlinkPairLocked(a, b peer.ID) error {
	for _, l := range m.net.LinksBetweenPeers(a, b) {
		if err := m.net.Unlink(l); err != nil {
			return err
		}
	}
	return nil
}

// linkLocked links a and b once, with the latency the network's faults give the
// pair.
func (m *Mocknet) linkLocked(a, b peer.ID) error {
	if len(m.net.LinksBetweenPeers(a, b)) > 0 {
		return nil
	}
	l, err := m.net.LinkPeers(a, b)
	if err != nil {
		return err
	}
	if m.faults != nil {
		if d := m.faults.latency(a, b); d > 0 {
			l.SetOptions(netmock.LinkOptions{Latency: d})
		}
	}
	return nil
}

// inboundOf is a stream a peer opened to id on proto, as the faults have it.
func (m *Mocknet) inboundOf(s network.Stream, proto protocol.ID) network.Stream {
	if m.faults == nil || len(m.faults.profile.Faults) == 0 {
		return s
	}
	return m.faults.accepted(s, proto)
}

// accepted is a stream a peer opened on proto, planned as it is handed on.
func (f *faulting) accepted(s network.Stream, proto protocol.ID) network.Stream {
	return f.on(f.plan(s.Conn().LocalPeer(), s.Conn().RemotePeer(), proto, network.DirInbound), s)
}
