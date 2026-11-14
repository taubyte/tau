package keyring

import (
	"context"
	"fmt"
	"slices"

	"google.golang.org/protobuf/proto"

	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
	"github.com/taubyte/tau/pkg/secrets/tdh"
)

// store keeps a new version of a client's key, encrypted to a ring. Only the leader
// writes, behind a barrier and a lock, since the storage has no conditional write.
//
// A version stored less than minInterval before stays the newest, and is what the
// caller gets back: two nodes of one service minting a key at once end with one.
// Past maxVersions the oldest versions go.
func (srv *server) store(req *keyringv2.StoreRequest) (*keyringv2.Stored, error) {
	ref := req.GetRef()
	if err := validRef(ref); err != nil {
		return nil, err
	}
	if len(req.GetR()) == 0 || len(req.GetEncrypted()) == 0 {
		return nil, fmt.Errorf("%w: a stored key needs its encryption", ErrInvalidRef)
	}
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if err := srv.storage.Sync(); err != nil {
		return nil, err
	}
	// Under the lock retire takes, so the ring cannot be judged unused between this
	// check and the write.
	if _, err := ring(srv.storage, req.GetRing()); err != nil {
		return nil, err
	}
	all, err := versions(srv.storage, ref)
	if err != nil {
		return nil, err
	}
	now := srv.clock.Now()
	next := uint64(1)
	if n := len(all); n > 0 {
		newest := all[n-1]
		if now.UnixNano()-newest.GetStoredAt() < srv.minInterval.Nanoseconds() {
			return &keyringv2.Stored{Newest: newest}, nil
		}
		next = newest.GetVersion() + 1
	}
	k := &keyringv2.StoredKey{
		Ref:       &keyringv2.KeyRef{Owner: ref.GetOwner(), Name: slices.Clone(ref.GetName())},
		Version:   next,
		Ring:      req.GetRing(),
		R:         req.GetR(),
		Encrypted: req.GetEncrypted(),
		StoredAt:  now.UnixNano(),
	}
	data, err := k.MarshalVT()
	if err != nil {
		return nil, err
	}
	writes := []Write{{Key: versionPath(ref, next), Value: data}}
	for _, old := range all[:max(0, len(all)+1-srv.maxVersions)] {
		writes = append(writes, Write{Key: versionPath(ref, old.GetVersion()), Delete: true})
	}
	if err := srv.storage.Write(writes...); err != nil {
		return nil, err
	}
	return &keyringv2.Stored{Newest: k, Stored: true}, nil
}

// remove deletes one version of a key, or every version when v is 0. Removing
// what is not there is nothing.
func (srv *server) remove(ref *keyringv2.KeyRef, v uint64) error {
	if err := validRef(ref); err != nil {
		return err
	}
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if v != 0 {
		return srv.storage.Write(Write{Key: versionPath(ref, v), Delete: true})
	}
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	all, err := versions(srv.storage, ref)
	if err != nil || len(all) == 0 {
		return err
	}
	writes := make([]Write, 0, len(all))
	for _, k := range all {
		writes = append(writes, Write{Key: versionPath(ref, k.GetVersion()), Delete: true})
	}
	return srv.storage.Write(writes...)
}

// key is one version of a stored key as this node holds it.
func (srv *server) key(ref *keyringv2.KeyRef, v uint64) (*keyringv2.StoredKey, error) {
	if err := validRef(ref); err != nil {
		return nil, err
	}
	return version(srv.storage, ref, v)
}

// partial applies this node's share to a stored key the request names. It never
// takes the bytes to decrypt from the caller: a member must not be an oracle for
// whatever a caller made up.
func (srv *server) partial(ctx context.Context, ref *keyringv2.KeyRef, v uint64) (*tdh.Partial, error) {
	k, err := srv.key(ref, v)
	if err != nil {
		return nil, err
	}
	share, err := srv.local.Get(ctx, k.GetRing())
	if err != nil {
		return nil, fmt.Errorf("this node holds no share of ring %s: %w", k.GetRing(), ErrNotFound)
	}
	return tdh.PartialDecrypt(share, &tdh.Wrapping{R: k.GetR(), WrappedDEK: k.GetEncrypted()})
}

// offered is the rings this node holds a share of, newest first, each as this node
// sees it, for a client to choose one by; the genesis ring last, when it holds it.
func (srv *server) offered(ctx context.Context) ([]*keyringv2.Ring, error) {
	all, err := rings(srv.storage)
	if err != nil {
		return nil, err
	}
	roster := srv.roster()
	out := make([]*keyringv2.Ring, 0, len(all))
	for _, r := range all {
		stored, err := srv.local.StoredAt(ctx, r.GetId())
		if err != nil {
			continue
		}
		live := 0
		for _, m := range r.GetMembers() {
			if slices.Contains(roster, m) {
				live++
			}
		}
		out = append(out, &keyringv2.Ring{
			Id:        r.GetId(),
			Epoch:     r.GetEpoch(),
			Public:    r.GetPublic(),
			Threshold: r.GetThreshold(),
			Members:   slices.Clone(r.GetMembers()),
			Age:       srv.clock.Now().Sub(stored).Nanoseconds(),
			Live:      uint32(live),
		})
	}
	if g, ok := srv.genesisRing(ctx); ok {
		out = append(out, g)
	}
	return out, nil
}

// clone copies a stored key so a caller's changes never reach what was read.
func clone(k *keyringv2.StoredKey) *keyringv2.StoredKey {
	return proto.Clone(k).(*keyringv2.StoredKey)
}
