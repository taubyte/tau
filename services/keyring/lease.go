package keyring

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"connectrpc.com/connect"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// release puts one copy a client no longer needs on a lease: lease long, never
// past the copy's expiry. It is advice, not a delete: a use of the copy before the
// lease ends ends the lease, and the copy stays. A copy already on a lease keeps
// that one; a copy not there is nothing to release.
func (srv *server) release(req *keyringv1.KeyRequest) error {
	ref, v, copyID := req.GetRef(), req.GetVersion(), req.GetCopy()
	if err := validRef(ref); err != nil {
		return err
	}
	if v == 0 || copyID == "" {
		return fmt.Errorf("%w: a release names a version and a copy", ErrInvalidRef)
	}
	if err := validNaming(v, copyID); err != nil {
		return err
	}
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	path := copyPath(ref, v, copyID)
	k, err := storedKey(srv.storage, path)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, held, err := leaseAt(srv.storage, leaseOf(path)); err != nil || held {
		return err
	}
	w, err := srv.leasing(k, srv.clock.Now().UnixNano())
	if err != nil {
		return err
	}
	return srv.storage.Write(w)
}

// leasing is the write putting k on a lease released at now: lease long, never past
// k's expiry, when the keyring deletes it anyway.
func (srv *server) leasing(k *keyringv1.StoredKey, now int64) (Write, error) {
	data, err := (&keyringv1.Lease{ReleasedAt: now, Until: min(now+srv.lease.Nanoseconds(), k.GetExpiresAt())}).MarshalVT()
	return Write{Key: leaseOf(pathOf(k)), Value: data}, err
}

// used records a use of k, which ends its lease. Only a copy on a lease, as this
// node sees it, costs a write. The leader ends the lease itself; another node sends
// the leader a read of exactly that copy, which is a use where the leader serves
// it, unless the read was sent here already. A use that does not reach the leader
// is logged and the read still answered: a client in use of a copy uses it again,
// and reaches the keyring at least once every time its hot keys last, well within a
// lease.
func (srv *server) used(ctx context.Context, k *keyringv1.StoredKey, sent bool) {
	l, held, err := leaseAt(srv.storage, leaseOf(pathOf(k)))
	if err != nil {
		logger.Warnf("reading the lease of %s: %s", pathOf(k), err)
		return
	}
	if !held {
		return
	}
	if srv.storage.Leading() {
		if err := srv.unlease(k, l.GetReleasedAt()); err != nil {
			logger.Warnf("ending the lease of %s: %s", pathOf(k), err)
		}
		return
	}
	if sent {
		logger.Warnf("a use of %s sent here found this node not leading", pathOf(k))
		return
	}
	if err := srv.useOnLeader(ctx, k); err != nil {
		logger.Warnf("telling the leader of a use of %s: %s", pathOf(k), err)
	}
}

func (srv *server) useOnLeader(ctx context.Context, k *keyringv1.StoredKey) error {
	id, err := srv.storage.Leader()
	if err != nil {
		return err
	}
	api, err := srv.keyringAt(id)
	if err != nil {
		return err
	}
	out := connect.NewRequest(&keyringv1.KeyRequest{Ref: k.GetRef(), Version: k.GetVersion(), Copy: k.GetCopy()})
	out.Header().Set(sentHeader, "1")
	ctx, cancel := context.WithTimeout(ctx, storageTimeout)
	defer cancel()
	_, err = api.Key(ctx, out)
	return err
}

// unlease ends k's lease, when it is still the one released at releasedAt: a use
// seen before a later release does not end that release's lease.
func (srv *server) unlease(k *keyringv1.StoredKey, releasedAt int64) error {
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	path := leaseOf(pathOf(k))
	l, held, err := leaseAt(srv.storage, path)
	if err != nil || !held || l.GetReleasedAt() != releasedAt {
		return err
	}
	return srv.storage.Write(Write{Key: path, Delete: true})
}

// unleaseHeld ends k's lease, if it has one. The caller holds the writing lock.
func (srv *server) unleaseHeld(k *keyringv1.StoredKey) error {
	path := leaseOf(pathOf(k))
	if _, held, err := leaseAt(srv.storage, path); err != nil || !held {
		return err
	}
	return srv.storage.Write(Write{Key: path, Delete: true})
}

// sweep deletes what the keyring keeps no longer: every copy expired, every copy
// whose lease ended with no use, each with its lease, and every lease of a copy
// gone. The leader runs it on every pass, before rings are retired, so a ring goes
// once the last copy encrypted to it does. It converges from whatever it finds: a
// pass missed or run twice changes nothing.
//
// Every open lease runs a whole lease from the last time roster, the keyring's
// nodes as this pass found them, or the newest ring's peers changed, or a pass
// found this node leading after one that did not: one ending sooner is restarted
// then. Nodes rejoining after a split bring the leases their side wrote while
// apart; restarted, each gives the side that kept using its copy a whole lease to
// show it.
//
// It holds the lock a release, a use and a store take, and reads behind a barrier:
// a use that ended a lease is never followed by the copy's deletion for that lease.
func (srv *server) sweep(roster []string) error {
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	now := srv.clock.Now().UnixNano()
	from, err := srv.leasesFrom(now, roster)
	if err != nil {
		return err
	}
	paths, err := srv.storage.Keys(keyPrefix)
	if err != nil {
		return err
	}
	expiry := map[string]int64{}
	writes := map[string]Write{}
	gone := func(path string) { writes[path] = Write{Key: path, Delete: true} }
	for _, p := range paths {
		k, err := storedKey(srv.storage, p)
		if err != nil {
			return err
		}
		expiry[p] = k.GetExpiresAt()
		if k.GetExpiresAt() <= now {
			gone(p)
		}
	}
	leases, err := srv.storage.Keys(leasePrefix)
	if err != nil {
		return err
	}
	for _, lp := range leases {
		l, ok, err := leaseAt(srv.storage, lp)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		p := copyOfLease(lp)
		expires, held := expiry[p]
		_, expired := writes[p]
		restarted := min(from+srv.lease.Nanoseconds(), expires)
		switch {
		case !held || expired:
			gone(lp)
		case max(l.GetUntil(), restarted) <= now:
			gone(p)
			gone(lp)
		case l.GetUntil() < restarted:
			data, err := (&keyringv1.Lease{ReleasedAt: l.GetReleasedAt(), Until: restarted}).MarshalVT()
			if err != nil {
				return err
			}
			writes[lp] = Write{Key: lp, Value: data}
		}
	}
	if len(writes) == 0 {
		return nil
	}
	out := make([]Write, 0, len(writes))
	for _, p := range slices.Sorted(maps.Keys(writes)) {
		out = append(out, writes[p])
	}
	return srv.storage.Write(out...)
}

// leasesFrom is when every open lease last restarted: when this node, leading,
// first swept, or last saw the roster or the newest ring's peers change. The roster
// changes as soon as discovery finds nodes rejoining; the ring's peers only once a
// ring over them is made, and stay as they are while discovery comes and goes.
func (srv *server) leasesFrom(now int64, roster []string) (int64, error) {
	all, err := rings(srv.storage)
	if err != nil {
		return 0, err
	}
	var peers []string
	if len(all) > 0 {
		peers = all[0].GetPeers()
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if !srv.leaseLed || !slices.Equal(roster, srv.leaseRoster) || !slices.Equal(peers, srv.leaseRing) {
		srv.leaseLed, srv.leaseRoster, srv.leaseRing, srv.leaseFrom = true, slices.Clone(roster), slices.Clone(peers), now
	}
	return srv.leaseFrom, nil
}

// notLeading forgets when the leases last restarted: the next pass that finds this
// node leading restarts them.
func (srv *server) notLeading() {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	srv.leaseLed = false
}
