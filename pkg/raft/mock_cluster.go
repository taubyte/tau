package raft

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

// NewMockCluster is a Cluster over a map that always leads: every write lands
// at once.
func NewMockCluster() *MockCluster {
	return &MockCluster{data: make(map[string][]byte), self: &member{}, term: 1}
}

type MockCluster struct {
	mu   sync.Mutex
	data map[string][]byte
	// self and term are the leadership the mock leads in: a member of its own, which
	// Replace makes another, in a term NextTerm moves on.
	self *member
	term uint64

	// entries takes what is proposed, one at a time, in the order proposed.
	entries  Entries
	applying sync.Mutex
}

// MockGroups opens MockClusters: a group of one that leads from the start, and
// applies a proposal to its Entries before Propose returns, as a member of a real
// group does.
type MockGroups struct{}

func (MockGroups) Group(_ string, opts ...Option) (Cluster, error) {
	var c cluster
	for _, apply := range opts {
		if err := apply(&c); err != nil {
			return nil, err
		}
	}
	m := NewMockCluster()
	m.entries = c.entries
	return m, nil
}

// Mark is what a snapshot of the group would carry from its Entries.
func (m *MockCluster) Mark() ([]byte, error) {
	m.applying.Lock()
	defer m.applying.Unlock()
	return m.entries.Mark()
}

// Restore tells its Entries the member was restored from a snapshot carrying mark,
// as a member of a real group is.
func (m *MockCluster) Restore(mark []byte) error {
	m.applying.Lock()
	defer m.applying.Unlock()
	return m.entries.Restored(mark)
}

func (m *MockCluster) Set(key string, value []byte, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(value))
	copy(cp, value)
	m.data[key] = cp
	return nil
}

func (m *MockCluster) Get(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[key]
	return v, ok
}

// TryGet never fails: a test needing a failing read builds its own store.
func (m *MockCluster) TryGet(key string) ([]byte, bool, error) {
	value, held := m.Get(key)
	return value, held, nil
}

func (m *MockCluster) Delete(key string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.data, key)
	return nil
}

func (m *MockCluster) Keys(prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := []string{}
	for k := range m.data {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (m *MockCluster) Batch(ops []BatchOp, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, op := range ops {
		switch {
		case op.Set != nil:
			cp := make([]byte, len(op.Set.Value))
			copy(cp, op.Set.Value)
			m.data[op.Set.Key] = cp
		case op.Delete != nil:
			delete(m.data, op.Delete.Key)
		}
	}
	return nil
}

func (m *MockCluster) Apply([]byte, time.Duration) (FSMResponse, error) { return FSMResponse{}, nil }
func (m *MockCluster) Close() error                                     { return nil }
func (m *MockCluster) Namespace() string                                { return "test" }
func (m *MockCluster) Barrier(time.Duration) error                      { return nil }
func (m *MockCluster) IsLeader() bool                                   { return true }
func (m *MockCluster) Settled() bool                                    { return true }
func (m *MockCluster) Leader() (peer.ID, error)                         { return "", nil }
func (m *MockCluster) State() State                                     { return Leader }
func (m *MockCluster) WaitForLeader(context.Context) error              { return nil }
func (m *MockCluster) Members() ([]Member, error)                       { return nil, nil }
func (m *MockCluster) AddVoter(peer.ID, time.Duration) error            { return nil }
func (m *MockCluster) RemoveServer(peer.ID, time.Duration) error        { return nil }
func (m *MockCluster) TransferLeadership() error                        { return nil }

// Leadership is the mock's member in its term, which it always leads in.
func (m *MockCluster) Leadership() (Leadership, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return Leadership{member: m.self, term: m.term}, true
}

// NextTerm has the mock lead in the term after its own: what a member that lost
// its lead and won it back reports.
func (m *MockCluster) NextTerm() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.term++
}

// Replace makes the mock another member of its group, leading in the same term: what
// a node whose member was taken down and built again can report.
func (m *MockCluster) Replace() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.self = &member{}
}

func (m *MockCluster) Propose(entry []byte, _ time.Duration) error {
	if m.entries == nil {
		return ErrNoEntries
	}
	m.applying.Lock()
	defer m.applying.Unlock()
	return m.entries.Apply(context.Background(), entry)
}
