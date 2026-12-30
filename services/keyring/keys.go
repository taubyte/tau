package keyring

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// store keeps a new version of a client's key, encrypted to a ring. Only the leader
// writes, behind a barrier and a lock, since the storage has no conditional write.
//
// A version stored less than minInterval before stays the newest, and is what the
// caller gets back: two nodes of one service minting a key at once end with one.
// Past maxVersions the oldest versions go, each with every copy of it.
func (srv *server) store(req *keyringv1.StoreRequest) (*keyringv1.Stored, error) {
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
			return &keyringv1.Stored{Newest: newest}, nil
		}
		next = newest.GetVersion() + 1
	}
	k := &keyringv1.StoredKey{
		Ref:       &keyringv1.KeyRef{Owner: ref.GetOwner(), Name: slices.Clone(ref.GetName())},
		Version:   next,
		Ring:      req.GetRing(),
		R:         req.GetR(),
		Encrypted: req.GetEncrypted(),
		StoredAt:  now.UnixNano(),
		Copy:      copyOf(req.GetRing(), req.GetR(), req.GetEncrypted()),
	}
	data, err := k.MarshalVT()
	if err != nil {
		return nil, err
	}
	writes := []Write{{Key: copyPath(ref, next, k.GetCopy()), Value: data}}
	for _, old := range pruned(all, srv.maxVersions-1) {
		writes = append(writes, Write{Key: copyPath(ref, old.GetVersion(), old.GetCopy()), Delete: true})
	}
	if err := srv.storage.Write(writes...); err != nil {
		return nil, err
	}
	return &keyringv1.Stored{Newest: k, Stored: true}, nil
}

// pruned is every copy of the versions past the newest keep of them, all being
// stored copies oldest first.
func pruned(all []*keyringv1.StoredKey, keep int) []*keyringv1.StoredKey {
	seen := 0
	for i := len(all) - 1; i >= 0; i-- {
		if i == len(all)-1 || all[i].GetVersion() != all[i+1].GetVersion() {
			seen++
		}
		if seen > keep {
			return all[:i+1]
		}
	}
	return nil
}

// remove deletes one copy of a key, every copy of version v when no copy is
// named, or every version when v is 0. Removing what is not there is nothing.
func (srv *server) remove(req *keyringv1.KeyRequest) error {
	ref, v, copyID := req.GetRef(), req.GetVersion(), req.GetCopy()
	if err := validRef(ref); err != nil {
		return err
	}
	if err := validNaming(v, copyID); err != nil {
		return err
	}
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if copyID != "" {
		return srv.storage.Write(Write{Key: copyPath(ref, v, copyID), Delete: true})
	}
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	all, err := copies(srv.storage, ref, v)
	if err != nil || len(all) == 0 {
		return err
	}
	writes := make([]Write, 0, len(all))
	for _, k := range all {
		writes = append(writes, Write{Key: copyPath(ref, k.GetVersion(), k.GetCopy()), Delete: true})
	}
	return srv.storage.Write(writes...)
}

// key is the stored copy req names as this node holds it.
func (srv *server) key(req *keyringv1.KeyRequest) (*keyringv1.StoredKey, error) {
	if err := validRef(req.GetRef()); err != nil {
		return nil, err
	}
	return version(srv.storage, req.GetRef(), req.GetVersion(), req.GetCopy())
}

// read is the stored copy req names as the keyring holds it, not only as this node
// has applied it so far: a copy this node has not seen is read where it was
// written. sent is a read another node already sent here, which goes no further.
func (srv *server) read(ctx context.Context, req *keyringv1.KeyRequest, sent bool) (*keyringv1.StoredKey, error) {
	k, err := srv.key(req)
	if !errors.Is(err, ErrNotFound) {
		return k, err
	}
	return srv.fromLeader(ctx, req, sent)
}

// fromLeader is a key this node does not hold, as the leader holds it: read here
// behind a barrier when this node leads, else asked of the leader once. Without a
// leader, what this node holds is all there is to answer with.
func (srv *server) fromLeader(ctx context.Context, req *keyringv1.KeyRequest, sent bool) (*keyringv1.StoredKey, error) {
	if srv.storage.Leading() {
		if err := srv.storage.Sync(); err != nil {
			return nil, err
		}
		return srv.key(req)
	}
	id, err := srv.storage.Leader()
	if sent || err != nil {
		return srv.key(req)
	}
	api, err := srv.keyringAt(id)
	if err != nil {
		return nil, err
	}
	out := connect.NewRequest(&keyringv1.KeyRequest{Ref: req.GetRef(), Version: req.GetVersion(), Copy: req.GetCopy()})
	out.Header().Set(sentHeader, "1")
	res, err := api.Key(ctx, out)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, fmt.Errorf("key %s version %d copy %q: %w", keyDir(req.GetRef()), req.GetVersion(), req.GetCopy(), ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// partial applies this node's share to the stored copy the request names. It never
// takes the bytes to decrypt from the caller: a peer must not be an oracle for
// whatever a caller made up. A key this node has not applied yet is read from the
// leader, so a member that lags still answers for a key just stored.
func (srv *server) partial(ctx context.Context, req *keyringv1.KeyRequest) (*tdh.Partial, error) {
	k, err := srv.read(ctx, req, false)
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
func (srv *server) offered(ctx context.Context) ([]*keyringv1.Ring, error) {
	all, err := rings(srv.storage)
	if err != nil {
		return nil, err
	}
	roster := srv.roster()
	out := make([]*keyringv1.Ring, 0, len(all))
	for _, r := range all {
		stored, err := srv.local.StoredAt(ctx, r.GetId())
		if err != nil {
			continue
		}
		live := 0
		for _, m := range r.GetPeers() {
			if slices.Contains(roster, m) {
				live++
			}
		}
		out = append(out, &keyringv1.Ring{
			Id:        r.GetId(),
			Epoch:     r.GetEpoch(),
			Public:    r.GetPublic(),
			Threshold: r.GetThreshold(),
			Peers:     slices.Clone(r.GetPeers()),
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
func clone(k *keyringv1.StoredKey) *keyringv1.StoredKey {
	return proto.Clone(k).(*keyringv1.StoredKey)
}
