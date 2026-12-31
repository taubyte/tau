package keyring

import (
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cloudflare/circl/group"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// Storage is where the keyring keeps its rings and the keys clients store: one
// order every keyring node reads, written only by the node leading it.
type Storage interface {
	Get(key string) ([]byte, bool, error)
	Keys(prefix string) ([]string, error)
	// Write applies writes in one step; a node that does not lead is refused.
	Write(writes ...Write) error
	// Sync returns once this node holds everything committed before it was called.
	Sync() error
	Leading() bool
	Leader() (peer.ID, error)
	// Healthy is whether the storage has a leader to write it.
	Healthy() bool
	Close() error
}

// Write is one key set, or deleted when Delete is set.
type Write struct {
	Key    string
	Value  []byte
	Delete bool
}

// storageTimeout bounds one write or barrier on the raft group.
const storageTimeout = 10 * time.Second

// raftStorage is Storage over a raft group.
type raftStorage struct{ cluster raft.Cluster }

func (s raftStorage) Get(key string) ([]byte, bool, error) { return s.cluster.TryGet(key) }

func (s raftStorage) Keys(prefix string) ([]string, error) { return s.cluster.Keys(prefix) }

func (s raftStorage) Write(writes ...Write) error {
	ops := make([]raft.BatchOp, 0, len(writes))
	for _, w := range writes {
		if w.Delete {
			ops = append(ops, raft.BatchOp{Delete: &raft.DeleteCommand{Key: w.Key}})
			continue
		}
		ops = append(ops, raft.BatchOp{Set: &raft.SetCommand{Key: w.Key, Value: w.Value}})
	}
	return s.cluster.Batch(ops, storageTimeout)
}

func (s raftStorage) Sync() error { return s.cluster.Barrier(storageTimeout) }

func (s raftStorage) Leading() bool { return s.cluster.IsLeader() }

func (s raftStorage) Leader() (peer.ID, error) { return s.cluster.Leader() }

func (s raftStorage) Healthy() bool {
	_, err := s.cluster.Leader()
	return err == nil
}

func (s raftStorage) Close() error { return s.cluster.Close() }

// The storage's keys carry no leading slash: the raft group joins them under its
// own prefix, and lists them back without one.
const (
	ringPrefix    = "rings/"
	roundPrefix   = "rounds/"
	retiredPrefix = "retired/"
	keyPrefix     = "keys/"
	leasePrefix   = "leases/"
	epochKey      = "epoch"

	// versionDigits pads a version so the storage's byte order is version order.
	versionDigits = 20
	// copyBytes is how much of a copy's hash names it.
	copyBytes = 16
)

var (
	// ErrInvalidRef is a key reference with no owner, no name, or a segment that
	// would cross into another key's path.
	ErrInvalidRef = errors.New("keyring: a key needs an owner and a name, each segment non-empty and without '/'")
	// ErrNotFound is a ring or a stored key the keyring does not hold.
	ErrNotFound = errors.New("keyring: not found")
)

// validRef reports whether ref names one key and nothing else.
func validRef(ref *keyringv1.KeyRef) error {
	if !validSegment(ref.GetOwner()) || len(ref.GetName()) == 0 {
		return ErrInvalidRef
	}
	for _, s := range ref.GetName() {
		if !validSegment(s) {
			return ErrInvalidRef
		}
	}
	return nil
}

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.Contains(s, "/")
}

func keyDir(ref *keyringv1.KeyRef) string {
	return keyPrefix + ref.GetOwner() + "/" + strings.Join(ref.GetName(), "/") + "/"
}

func versionPath(ref *keyringv1.KeyRef, version uint64) string {
	return keyDir(ref) + fmt.Sprintf("%0*d", versionDigits, version)
}

// copyPath is where one copy of a version is kept. Each copy is its own entry, so
// groups formed apart that each stored a copy of one version keep both once they
// merge.
func copyPath(ref *keyringv1.KeyRef, version uint64, copyID string) string {
	return versionPath(ref, version) + "/" + copyID
}

// leaseOf is where the lease of the copy kept at path is, when it has one: one
// entry per copy, beside none of the copy's own.
func leaseOf(path string) string {
	return leasePrefix + strings.TrimPrefix(path, keyPrefix)
}

// copyOfLease is the path of the copy a lease kept at path is of.
func copyOfLease(path string) string {
	return keyPrefix + strings.TrimPrefix(path, leasePrefix)
}

func pathOf(k *keyringv1.StoredKey) string {
	return copyPath(k.GetRef(), k.GetVersion(), k.GetCopy())
}

// leaseAt is the lease kept at path, if there is one.
func leaseAt(s Storage, path string) (*keyringv1.Lease, bool, error) {
	raw, held, err := s.Get(path)
	if err != nil || !held {
		return nil, false, err
	}
	l := new(keyringv1.Lease)
	if err := codec.DecodeNonEmpty(raw, l); err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	return l, true, nil
}

// copyOf names a copy by what was stored: the same bytes in the same ring are the
// same copy, wherever they were stored.
func copyOf(ring string, r, encrypted []byte) string {
	h := sha256.New()
	h.Write([]byte("tau/keyring/copy/v1"))
	for _, part := range [][]byte{[]byte(ring), r, encrypted} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write(part)
	}
	return hex.EncodeToString(h.Sum(nil)[:copyBytes])
}

// versions is every stored copy of ref, oldest first.
func versions(s Storage, ref *keyringv1.KeyRef) ([]*keyringv1.StoredKey, error) {
	return copies(s, ref, 0)
}

// copies is every stored copy of version v of ref, or of every version when v is
// 0, oldest first. A key named below ref has none of them.
func copies(s Storage, ref *keyringv1.KeyRef, v uint64) ([]*keyringv1.StoredKey, error) {
	dir := keyDir(ref)
	prefix := dir
	if v != 0 {
		prefix = versionPath(ref, v) + "/"
	}
	paths, err := s.Keys(prefix)
	if err != nil {
		return nil, err
	}
	out := make([]*keyringv1.StoredKey, 0, len(paths))
	for _, p := range paths {
		digits, copyID, ok := strings.Cut(strings.TrimPrefix(p, dir), "/")
		if !ok || len(digits) != versionDigits || !validCopy(copyID) {
			continue
		}
		n, err := strconv.ParseUint(digits, 10, 64)
		if err != nil || (v != 0 && n != v) {
			continue
		}
		k, err := storedKey(s, p)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	slices.SortFunc(out, newer)
	return out, nil
}

// newer orders stored copies the way every node does from the same state, from
// what each entry carries: by version, then by how many nodes back its ring, then
// when stored, then by copy.
func newer(a, b *keyringv1.StoredKey) int {
	if c := cmpUint(a.GetVersion(), b.GetVersion()); c != 0 {
		return c
	}
	if c := cmp.Compare(a.GetMembers(), b.GetMembers()); c != 0 {
		return c
	}
	if c := cmp.Compare(a.GetStoredAt(), b.GetStoredAt()); c != 0 {
		return c
	}
	return strings.Compare(a.GetCopy(), b.GetCopy())
}

// validCopy is whether s can name a copy: what copyOf makes.
func validCopy(s string) bool {
	if len(s) != 2*copyBytes {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

func cmpUint(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func storedKey(s Storage, path string) (*keyringv1.StoredKey, error) {
	raw, held, err := s.Get(path)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, fmt.Errorf("%s: %w", path, ErrNotFound)
	}
	k := new(keyringv1.StoredKey)
	if err := codec.DecodeNonEmpty(raw, k); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}

// version is one stored copy of ref: the one named, the newest copy of version v
// when no copy is named, or the newest of all when v is 0.
func version(s Storage, ref *keyringv1.KeyRef, v uint64, copyID string) (*keyringv1.StoredKey, error) {
	return lasting(s, ref, v, copyID, math.MinInt64)
}

// lasting is version, the newest picked only among copies expiring after past, in
// unix nanoseconds: no client seals anything new under a copy the keyring is about
// to delete. A copy named is answered until it is deleted.
func lasting(s Storage, ref *keyringv1.KeyRef, v uint64, copyID string, past int64) (*keyringv1.StoredKey, error) {
	if err := validNaming(v, copyID); err != nil {
		return nil, err
	}
	if copyID != "" {
		return storedKey(s, copyPath(ref, v, copyID))
	}
	all, err := copies(s, ref, v)
	if err != nil {
		return nil, err
	}
	if k := newest(all, past); k != nil {
		return k, nil
	}
	return nil, fmt.Errorf("key %s version %d: %w", keyDir(ref), v, ErrNotFound)
}

// newest is the last of copies, oldest first, expiring after past.
func newest(all []*keyringv1.StoredKey, past int64) *keyringv1.StoredKey {
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].GetExpiresAt() > past {
			return all[i]
		}
	}
	return nil
}

// validNaming is whether a version and a copy name stored copies: a copy names one
// of a version, never of the newest.
func validNaming(v uint64, copyID string) error {
	if copyID == "" {
		return nil
	}
	if v == 0 || !validCopy(copyID) {
		return fmt.Errorf("%w: copy %q of version %d", ErrInvalidRef, copyID, v)
	}
	return nil
}

// rings is every ring the storage holds that is not retired, newest first.
func rings(s Storage) ([]*keyringv1.StoredRing, error) {
	paths, err := s.Keys(ringPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]*keyringv1.StoredRing, 0, len(paths))
	for _, p := range paths {
		r, err := ringAt(s, p)
		// A ring retired between the listing and its read is no ring any more.
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *keyringv1.StoredRing) int {
		if c := cmpUint(b.GetEpoch(), a.GetEpoch()); c != 0 {
			return c
		}
		return strings.Compare(a.GetId(), b.GetId())
	})
	return out, nil
}

func ring(s Storage, id string) (*keyringv1.StoredRing, error) {
	return ringAt(s, ringPrefix+id)
}

func ringAt(s Storage, path string) (*keyringv1.StoredRing, error) {
	raw, held, err := s.Get(path)
	if err != nil {
		return nil, err
	}
	if !held {
		return nil, fmt.Errorf("ring %s: %w", strings.TrimPrefix(path, ringPrefix), ErrNotFound)
	}
	r := new(keyringv1.StoredRing)
	if err := codec.DecodeNonEmpty(raw, r); err != nil {
		return nil, fmt.Errorf("ring %s: %w", path, err)
	}
	return r, nil
}

// retired is whether the ring was retired: its shares can go.
func retired(s Storage, id string) (bool, error) {
	_, held, err := s.Get(retiredPrefix + id)
	return held, err
}

// epoch is the last epoch a round was started at.
func epoch(s Storage) (uint64, error) {
	raw, held, err := s.Get(epochKey)
	if err != nil || !held {
		return 0, err
	}
	return strconv.ParseUint(string(raw), 10, 64)
}

func publicOf(r *keyringv1.StoredRing) (group.Element, error) {
	pub := tdh.Group.NewElement()
	if err := pub.UnmarshalBinary(r.GetPublic()); err != nil {
		return nil, fmt.Errorf("ring %s's public half: %w", r.GetId(), err)
	}
	return pub, nil
}

func verificationOf(r *keyringv1.StoredRing) ([]group.Element, error) {
	out := make([]group.Element, len(r.GetVerification()))
	for i, b := range r.GetVerification() {
		e := tdh.Group.NewElement()
		if err := e.UnmarshalBinary(b); err != nil {
			return nil, fmt.Errorf("ring %s's verification coefficient %d: %w", r.GetId(), i, err)
		}
		out[i] = e
	}
	return out, nil
}
