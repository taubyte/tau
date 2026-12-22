package keyring

import (
	"errors"
	"fmt"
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
	epochKey      = "epoch"

	// versionDigits pads a version so the storage's byte order is version order.
	versionDigits = 20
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

// versions is every stored version of ref, oldest first.
func versions(s Storage, ref *keyringv1.KeyRef) ([]*keyringv1.StoredKey, error) {
	dir := keyDir(ref)
	paths, err := s.Keys(dir)
	if err != nil {
		return nil, err
	}
	out := make([]*keyringv1.StoredKey, 0, len(paths))
	for _, p := range paths {
		rest := strings.TrimPrefix(p, dir)
		if len(rest) != versionDigits || strings.Contains(rest, "/") {
			continue // a key named below this one
		}
		if _, err := strconv.ParseUint(rest, 10, 64); err != nil {
			continue
		}
		k, err := storedKey(s, p)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b *keyringv1.StoredKey) int {
		return cmpUint(a.GetVersion(), b.GetVersion())
	})
	return out, nil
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

// version is one version of ref, the newest when version is 0.
func version(s Storage, ref *keyringv1.KeyRef, v uint64) (*keyringv1.StoredKey, error) {
	if v != 0 {
		return storedKey(s, versionPath(ref, v))
	}
	all, err := versions(s, ref)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return nil, fmt.Errorf("key %s: %w", keyDir(ref), ErrNotFound)
	}
	return all[len(all)-1], nil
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
