package queue

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/taubyte/tau/pkg/raft"
)

// fakeStore wraps raft.MockCluster, whose leader is a no-op, with a follower, a
// failing write, a write whose answer is lost and barrier ordering. The state still
// lives in the mock. A kernel, when there is one, sees every write land.
type fakeStore struct {
	*raft.MockCluster
	kernel *kernel

	mu          sync.Mutex
	follower    bool
	calls       []string
	beforeBatch func()
	batchErr    error
	answerErr   error
	keysErr     error
}

func newStore() *fakeStore {
	return &fakeStore{MockCluster: raft.NewMockCluster()}
}

func (s *fakeStore) IsLeader() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.follower
}

func (s *fakeStore) Leadership() (raft.Leadership, bool) {
	lead, _ := s.MockCluster.Leadership()
	return lead, s.IsLeader()
}

func (s *fakeStore) stepDown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.follower = true
}

func (s *fakeStore) lead() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.follower = false
}

func (s *fakeStore) failBatches(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.batchErr = err
}

// loseAnswers applies every write and answers it with err, as a raft whose entry
// committed after the proposer gave up on it.
func (s *fakeStore) loseAnswers(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answerErr = err
}

func (s *fakeStore) failKeys(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keysErr = err
}

func (s *fakeStore) onBatch(hook func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeBatch = hook
}

func (s *fakeStore) called(op string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, op)
}

// trace returns the operations seen since the last reset.
func (s *fakeStore) trace() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *fakeStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = nil
}

func (s *fakeStore) Get(key string) ([]byte, bool) {
	s.called("get")
	return s.MockCluster.Get(key)
}

func (s *fakeStore) Keys(prefix string) ([]string, error) {
	s.called("keys")
	s.mu.Lock()
	err := s.keysErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.MockCluster.Keys(prefix)
}

func (s *fakeStore) Barrier(timeout time.Duration) error {
	s.called("barrier")
	if !s.IsLeader() {
		return raft.ErrNotLeader
	}
	return nil
}

func (s *fakeStore) Batch(ops []raft.BatchOp, timeout time.Duration) error {
	s.called("batch")
	if !s.IsLeader() {
		return raft.ErrNotLeader
	}

	s.mu.Lock()
	hook, err, lost := s.beforeBatch, s.batchErr, s.answerErr
	s.mu.Unlock()

	if err != nil {
		return err
	}
	if hook != nil {
		hook()
	}
	if s.kernel != nil {
		s.kernel.writing()
	}
	err = s.MockCluster.Batch(ops, timeout)
	if s.kernel != nil {
		s.kernel.wrote(s.MockCluster)
	}
	if err == nil && lost != nil {
		return lost
	}
	return err
}

// put writes straight into the underlying state, to plant something this
// package did not write. The kernel answers only for what the package writes.
func (s *fakeStore) put(key string, value []byte) {
	if s.kernel != nil {
		s.kernel.plant(key)
	}
	if err := s.MockCluster.Set(key, value, time.Second); err != nil {
		panic(err)
	}
}

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newClock() *testClock {
	return &testClock{at: time.Date(2026, 8, 31, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// harness is a queue, the group and store under it, the clock it reads and the
// kernel that watches every call made through it and every write it lands.
type harness struct {
	*watched
	group  *Group
	store  *fakeStore
	clock  *testClock
	kernel *kernel
}

func newHarness(t testing.TB, cfg Config) *harness {
	t.Helper()
	store := newStore()
	clock := newClock()
	store.kernel = newKernel(t, clock)
	if cfg.Name == "" {
		cfg.Name = "build"
	}
	group, err := NewGroup(store, WithClock(clock.now))
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	h := &harness{group: group, store: store, clock: clock, kernel: store.kernel}
	h.watched = h.open(t, cfg)
	return h
}

// open is the queue cfg describes, on the harness's group, under its kernel.
func (h *harness) open(t testing.TB, cfg Config) *watched {
	t.Helper()
	q, err := h.group.Open(cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return h.kernel.watch(cfg, q)
}

// depthReader is a queue, as a test reads its depth.
type depthReader interface {
	Depth() (ready, claimed int, err error)
}

// depthOf is q's depth. A depth it cannot read fails t and reads as -1, -1, which
// no assertion takes for a depth; t.Errorf is safe from a condition Eventually polls.
func depthOf(t testing.TB, q depthReader) (ready, claimed int) {
	t.Helper()
	ready, claimed, err := q.Depth()
	if err != nil {
		t.Errorf("Depth: %v", err)
		return -1, -1
	}
	return ready, claimed
}

// deadLetter opens the queue exhausted items move to, from the same group.
func (h *harness) deadLetter(t testing.TB) *watched {
	t.Helper()
	return h.open(t, Config{Name: h.Config().DeadLetter})
}

func (h *harness) mustPush(t *testing.T, id, data string) {
	t.Helper()
	if err := h.Push(id, []byte(data)); err != nil {
		t.Fatalf("Push(%q): %v", id, err)
	}
}

func (h *harness) mustClaim(t *testing.T) Delivery {
	t.Helper()
	d, err := h.Claim()
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return d
}

func (h *harness) mustNotClaim(t *testing.T) {
	t.Helper()
	d, err := h.Claim()
	if err != ErrNoItem {
		t.Fatalf("Claim: got (%+v, %v), want ErrNoItem", d, err)
	}
}
