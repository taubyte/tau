package keyring

import (
	"crypto/rand"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/cloudflare/circl/secretsharing"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// memStorage is a Storage in a map, always leading: what a group that agreed on it
// holds, with nothing of raft in the way.
type memStorage struct {
	mu   sync.Mutex
	kept map[string][]byte
}

func newMemStorage() *memStorage { return &memStorage{kept: map[string][]byte{}} }

func (m *memStorage) Get(key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.kept[key]
	return v, ok, nil
}

func (m *memStorage) Keys(prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, k := range slices.Sorted(maps.Keys(m.kept)) {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out, nil
}

func (m *memStorage) Write(writes ...Write) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, w := range writes {
		if w.Delete {
			delete(m.kept, w.Key)
			continue
		}
		m.kept[w.Key] = w.Value
	}
	return nil
}

func (*memStorage) Sync() error              { return nil }
func (*memStorage) Leading() bool            { return true }
func (*memStorage) Leader() (peer.ID, error) { return "", nil }
func (*memStorage) Healthy() bool            { return true }
func (*memStorage) Close() error             { return nil }

// wrapped is a key encrypted to public, as a client stores it.
func wrapped(t *testing.T, public []byte, r *keyringv1.KeyRef, ring string) *tdh.Wrapping {
	t.Helper()
	pub := tdh.Group.NewElement()
	require.NoError(t, pub.UnmarshalBinary(public))
	w, err := tdh.Wrap(pub, newKey(t), aad(r, ring))
	require.NoError(t, err)
	return w
}

// copyAt writes one copy of version v of r, encrypted to ring, stored at when and
// expiring never, as a merge of groups formed apart leaves it.
func copyAt(t *testing.T, s Storage, r *keyringv1.KeyRef, v uint64, ring *keyringv1.StoredRing, when int64) *keyringv1.StoredKey {
	t.Helper()
	w := wrapped(t, ring.GetPublic(), r, ring.GetId())
	k := &keyringv1.StoredKey{
		Ref: r, Version: v, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK, StoredAt: when, Copy: copyOf(ring.GetId(), w.R, w.WrappedDEK),
		ExpiresAt: math.MaxInt64, Members: uint32(len(ring.GetPeers())),
	}
	data, err := k.MarshalVT()
	require.NoError(t, err)
	require.NoError(t, s.Write(Write{Key: copyPath(r, v, k.GetCopy()), Value: data}))
	return k
}

// aRing is a ring record with a public half and its peers, and nothing else of a
// round.
func aRing(t *testing.T, s Storage, id string, peers ...string) *keyringv1.StoredRing {
	t.Helper()
	public, err := tdh.Group.RandomElement(rand.Reader).MarshalBinary()
	require.NoError(t, err)
	r := &keyringv1.StoredRing{Id: id, Epoch: 1, Public: public, Threshold: 1, Peers: peers}
	data, err := r.MarshalVT()
	require.NoError(t, err)
	require.NoError(t, s.Write(Write{Key: ringPrefix + id, Value: data}))
	return r
}

// naming is a version and a copy a request names.
type naming struct {
	v      uint64
	copyID string
}

// byCopy is a and b ordered by their copy ids.
func byCopy(a, b *keyringv1.StoredKey) (*keyringv1.StoredKey, *keyringv1.StoredKey) {
	if a.GetCopy() < b.GetCopy() {
		return a, b
	}
	return b, a
}

// Every copy of a version is its own entry, and every node orders them the same:
// by version, then how many nodes back its ring, then when stored, then copy id.
// Any copy is read by what names it.
func TestCopiesOfOneVersionAreOrderedTheSameEverywhere(t *testing.T) {
	s := newMemStorage()
	r := ref("k")
	first, second := aRing(t, s, "a"), aRing(t, s, "b")

	low, high := byCopy(copyAt(t, s, r, 1, first, 10), copyAt(t, s, r, 1, second, 10))
	all, err := versions(s, r)
	require.NoError(t, err)
	require.Len(t, all, 2, "a merge keeps both copies")
	assert.True(t, proto.Equal(low, all[0]))
	assert.True(t, proto.Equal(high, all[1]))
	for _, v := range []uint64{0, 1} {
		got, err := version(s, r, v, "")
		require.NoError(t, err)
		assert.True(t, proto.Equal(high, got), "stored at once, the higher copy id is the newest")
	}
	for _, k := range []*keyringv1.StoredKey{low, high} {
		got, err := version(s, r, 1, k.GetCopy())
		require.NoError(t, err)
		assert.True(t, proto.Equal(k, got))
	}

	later := copyAt(t, s, r, 1, first, 11)
	got, err := version(s, r, 0, "")
	require.NoError(t, err)
	assert.True(t, proto.Equal(later, got), "a later copy is newer whatever its id")
	backed := copyAt(t, s, r, 1, aRing(t, s, "c", "p1", "p2", "p3"), 1)
	got, err = version(s, r, 0, "")
	require.NoError(t, err)
	assert.True(t, proto.Equal(backed, got), "a copy backed by more nodes is newer whenever stored")
	newest := copyAt(t, s, r, 2, second, 1)
	got, err = version(s, r, 0, "")
	require.NoError(t, err)
	assert.True(t, proto.Equal(newest, got), "a later version is newer whenever stored")

	_, err = version(s, r, 3, "")
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = version(s, r, 1, strings.Repeat("0", 2*copyBytes))
	assert.ErrorIs(t, err, ErrNotFound)
	for _, bad := range []naming{{0, low.GetCopy()}, {1, strings.ToUpper(low.GetCopy())}, {1, "short"}, {1, low.GetCopy() + "/x"}} {
		_, err = version(s, r, bad.v, bad.copyID)
		assert.ErrorIs(t, err, ErrInvalidRef, "version %d copy %q", bad.v, bad.copyID)
	}

	// A copy id is what was stored, each part of it whole.
	assert.Equal(t, copyOf("a", []byte("bc"), []byte("d")), copyOf("a", []byte("bc"), []byte("d")))
	assert.NotEqual(t, copyOf("a", []byte("bc"), []byte("d")), copyOf("ab", []byte("c"), []byte("d")))
	assert.NotEqual(t, copyOf("a", []byte("b"), []byte("cd")), copyOf("a", []byte("bc"), []byte("d")))
	assert.True(t, validCopy(copyOf("a", nil, nil)))

	// A key named below this one holds none of its copies.
	below := ref("k", "00000000000000000001")
	copyAt(t, s, below, 1, first, 99)
	all, err = versions(s, r)
	require.NoError(t, err)
	assert.Len(t, all, 5)
	all, err = copies(s, r, 1)
	require.NoError(t, err)
	assert.Len(t, all, 4)
}

// Past maxVersions the oldest versions are released, every copy of each, and go once
// a lease passes with no use; every copy of a version kept stays. A stored copy is
// named by what was stored.
func TestPruningCountsVersionsAndKeepsEveryCopyOfAKeptOne(t *testing.T) {
	s := newMemStorage()
	srv := idle(t, s)
	srv.maxVersions = 2
	r := ref("k")
	first, second := aRing(t, s, "a"), aRing(t, s, "b")
	old := []*keyringv1.StoredKey{copyAt(t, s, r, 1, first, 1), copyAt(t, s, r, 1, second, 1)}
	kept := []*keyringv1.StoredKey{copyAt(t, s, r, 2, first, 2), copyAt(t, s, r, 2, second, 2)}

	w := wrapped(t, second.GetPublic(), r, second.GetId())
	stored, err := srv.store(&keyringv1.StoreRequest{Ref: r, Ring: second.GetId(), R: w.R, Encrypted: w.WrappedDEK})
	require.NoError(t, err)
	require.True(t, stored.GetStored())
	assert.EqualValues(t, 3, stored.GetNewest().GetVersion())
	assert.Equal(t, copyOf(second.GetId(), w.R, w.WrappedDEK), stored.GetNewest().GetCopy())

	all, err := versions(s, r)
	require.NoError(t, err)
	require.Len(t, all, 5, "a version past maxVersions went at once")
	for _, k := range old {
		_, held, err := leaseAt(s, leaseOf(pathOf(k)))
		require.NoError(t, err)
		assert.True(t, held, "a copy of the oldest version was not released past maxVersions")
	}

	require.NoError(t, srv.sweep(nil))
	srv.clock = &fakeClock{at: time.Now().Add(srv.lease)}
	require.NoError(t, srv.sweep(nil))
	all, err = versions(s, r)
	require.NoError(t, err)
	require.Len(t, all, 3)
	for _, k := range kept {
		got, err := version(s, r, 2, k.GetCopy())
		require.NoError(t, err)
		assert.True(t, proto.Equal(k, got), "a copy of a version kept went")
		_, held, err := leaseAt(s, leaseOf(pathOf(k)))
		require.NoError(t, err)
		assert.False(t, held, "a copy of a version kept was released")
	}
	for _, k := range old {
		_, err = version(s, r, 1, k.GetCopy())
		assert.ErrorIs(t, err, ErrNotFound, "a copy of the oldest version stayed a lease past maxVersions")
	}
	got, err := version(s, r, 0, "")
	require.NoError(t, err)
	assert.True(t, proto.Equal(stored.GetNewest(), got))
}

// A release names one copy, by its version and copy id, and deletes nothing: it
// puts that copy alone on a lease.
func TestAReleaseNamesOneCopyAndDeletesNothing(t *testing.T) {
	s := newMemStorage()
	srv := idle(t, s)
	h := &keyringHandler{srv}
	r := ref("k")
	first, second := aRing(t, s, "a"), aRing(t, s, "b")
	a, b := copyAt(t, s, r, 1, first, 1), copyAt(t, s, r, 1, second, 1)

	for _, bad := range []naming{{0, ""}, {1, ""}, {0, a.GetCopy()}, {1, "short"}} {
		_, err := h.Release(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r, Version: bad.v, Copy: bad.copyID}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "version %d copy %q", bad.v, bad.copyID)
	}
	_, err := h.Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r, Copy: a.GetCopy()}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a copy of no version")

	_, err = h.Release(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r, Version: 1, Copy: a.GetCopy()}))
	require.NoError(t, err)
	all, err := versions(s, r)
	require.NoError(t, err)
	assert.Len(t, all, 2, "a release deleted a copy")
	_, held, err := leaseAt(s, leaseOf(pathOf(a)))
	require.NoError(t, err)
	assert.True(t, held)
	_, held, err = leaseAt(s, leaseOf(pathOf(b)))
	require.NoError(t, err)
	assert.False(t, held, "a release of one copy put another on a lease")

	require.NoError(t, srv.release(&keyringv1.KeyRequest{Ref: r, Version: 1, Copy: strings.Repeat("0", 2*copyBytes)}), "releasing what is not there is nothing")
	leases, err := s.Keys(leasePrefix)
	require.NoError(t, err)
	assert.Len(t, leases, 1)
}

// A partial is made against the stored copy the request names, never another copy
// of its version.
func TestAPartialIsMadeAgainstTheCopyTheRequestNames(t *testing.T) {
	s := newMemStorage()
	srv := idle(t, s)
	r := ref("k")
	ring := aRing(t, s, "a")
	low, high := byCopy(copyAt(t, s, r, 1, ring, 1), copyAt(t, s, r, 1, ring, 1))
	id, err := tdh.ParticipantID("self")
	require.NoError(t, err)
	share := secretsharing.Share{ID: id, Value: tdh.Group.RandomNonZeroScalar(rand.Reader)}
	require.NoError(t, srv.local.Put(t.Context(), ring.GetId(), share))

	for _, k := range []*keyringv1.StoredKey{low, high} {
		want, err := tdh.PartialDecrypt(share, &tdh.Wrapping{R: k.GetR(), WrappedDEK: k.GetEncrypted()})
		require.NoError(t, err)
		got, err := srv.partial(t.Context(), &keyringv1.KeyRequest{Ref: r, Version: 1, Copy: k.GetCopy()})
		require.NoError(t, err)
		assert.Equal(t, want.D, got.D)
	}
	want, err := tdh.PartialDecrypt(share, &tdh.Wrapping{R: high.GetR(), WrappedDEK: high.GetEncrypted()})
	require.NoError(t, err)
	got, err := srv.partial(t.Context(), &keyringv1.KeyRequest{Ref: r, Version: 1})
	require.NoError(t, err)
	assert.Equal(t, want.D, got.D, "a version without a copy is its newest copy")

	// A ring stays while any copy is encrypted to it.
	used, err := ringsInUse(s)
	require.NoError(t, err)
	assert.True(t, used[ring.GetId()])
	require.NoError(t, s.Write(Write{Key: pathOf(high), Delete: true}))
	used, err = ringsInUse(s)
	require.NoError(t, err)
	assert.True(t, used[ring.GetId()], "a ring went with one copy while another is encrypted to it")
}
