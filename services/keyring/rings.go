package keyring

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// reconcile is one pass of the keyring's upkeep. Every node repairs the shares it
// should hold and drops those of retired rings; the leader also retires rounds that
// will never finish, makes a ring when one is due, deletes the copies expired or
// whose lease ended, and retires rings no stored key is encrypted to.
func (srv *server) reconcile(ctx context.Context) error {
	failures := []error{srv.repair(ctx), srv.dropRetired(ctx)}
	if !srv.storage.Leading() {
		srv.notLeading()
		return errors.Join(failures...)
	}
	failures = append(failures, srv.abandon(), srv.ringIfDue(ctx), srv.sweep(srv.roster()), srv.retire())
	return errors.Join(failures...)
}

// ringIfDue makes a ring when there is none, when the roster changed, or when the
// newest ring is older than ringEvery.
//
// Discovery does not hand every node the same roster at the same instant, so a
// changed roster has to be seen on two passes in a row before it is worth a round.
func (srv *server) ringIfDue(ctx context.Context) error {
	all, err := rings(srv.storage)
	if err != nil {
		return err
	}
	peers := srv.roster()
	if len(all) > 0 {
		newest := all[0]
		if slices.Equal(newest.GetPeers(), peers) {
			srv.rememberRoster(peers)
			if !srv.aged(ctx, newest) {
				return nil
			}
		} else if !srv.rememberRoster(peers) {
			srv.wakeSoon()
			return nil
		}
	}
	// A leader new to the role may not have applied everything committed before it:
	// an epoch read short of that is one taken twice.
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	last, err := epoch(srv.storage)
	if err != nil {
		return err
	}
	next := last + 1
	id := roundID(next, peers)
	started, err := (&keyringv1.StoredRound{Id: id, Epoch: next, Peers: peers, StartedAt: srv.clock.Now().UnixNano()}).MarshalVT()
	if err != nil {
		return err
	}
	// The round is on record before anybody makes a share of it, so a leader that
	// loses the role mid-round leaves its successor something to retire.
	if err := srv.storage.Write(
		Write{Key: epochKey, Value: []byte(strconv.FormatUint(next, 10))},
		Write{Key: roundPrefix + id, Value: started},
	); err != nil {
		return fmt.Errorf("starting round %s at epoch %d: %w", id, next, err)
	}
	if _, err := srv.generateRing(ctx, next, peers); err != nil {
		return errors.Join(err, srv.retireRound(id, next))
	}
	return nil
}

// abandon retires every round started longer ago than a round may take and never
// recorded as a ring: its leader lost the role or gave up on it.
func (srv *server) abandon() error {
	paths, err := srv.storage.Keys(roundPrefix)
	if err != nil {
		return err
	}
	var failures []error
	for _, p := range paths {
		raw, held, err := srv.storage.Get(p)
		if err != nil || !held {
			failures = append(failures, err)
			continue
		}
		r := new(keyringv1.StoredRound)
		if err := codec.DecodeNonEmpty(raw, r); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", p, err))
			continue
		}
		if srv.clock.Now().UnixNano()-r.GetStartedAt() < (2 * srv.roundTimeout).Nanoseconds() {
			continue
		}
		failures = append(failures, srv.retireRound(r.GetId(), r.GetEpoch()))
	}
	return errors.Join(failures...)
}

// retireRound clears a round that will not be recorded and marks it retired, so a
// peer that finished it drops its share.
func (srv *server) retireRound(id string, epoch uint64) error {
	return srv.storage.Write(
		Write{Key: roundPrefix + id, Delete: true},
		Write{Key: retiredPrefix + id, Value: []byte(strconv.FormatUint(epoch, 10))},
	)
}

// aged is whether ring is older than ringEvery, by when this node stored its share.
// A leader holding no share of the newest ring is not in it, so its roster
// differs and that is what makes the round.
func (srv *server) aged(ctx context.Context, r *keyringv1.StoredRing) bool {
	if srv.ringEvery <= 0 {
		return false
	}
	stored, err := srv.local.StoredAt(ctx, r.GetId())
	if err != nil {
		return false
	}
	return srv.clock.Now().Sub(stored) >= srv.ringEvery
}

// rememberRoster records the roster this pass saw and reports whether the previous
// pass saw the same one.
func (srv *server) rememberRoster(peers []string) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	seen := slices.Equal(srv.lastRoster, peers)
	srv.lastRoster = slices.Clone(peers)
	return seen
}

// retire drops every ring but the newest that no stored key is encrypted to. A
// retired ring leaves a mark, so its peers drop their shares on seeing the mark
// and never on missing a record they have not replicated yet.
//
// It holds the lock a store takes and reads behind a barrier: a store that checked
// its ring is there and wrote a key to it can never land after its ring was judged
// unused, which would leave a key no share can open.
func (srv *server) retire() error {
	srv.writing.Lock()
	defer srv.writing.Unlock()
	if err := srv.storage.Sync(); err != nil {
		return err
	}
	all, err := rings(srv.storage)
	if err != nil || len(all) < 2 {
		return err
	}
	used, err := ringsInUse(srv.storage)
	if err != nil {
		return err
	}
	var writes []Write
	for _, r := range all[1:] {
		if used[r.GetId()] {
			continue
		}
		writes = append(writes,
			Write{Key: ringPrefix + r.GetId(), Delete: true},
			Write{Key: retiredPrefix + r.GetId(), Value: []byte(strconv.FormatUint(r.GetEpoch(), 10))})
	}
	if len(writes) == 0 {
		return nil
	}
	return srv.storage.Write(writes...)
}

// ringsInUse is every ring some stored copy of a key is encrypted to.
func ringsInUse(s Storage) (map[string]bool, error) {
	paths, err := s.Keys(keyPrefix)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, p := range paths {
		k, err := storedKey(s, p)
		if err != nil {
			return nil, err
		}
		used[k.GetRing()] = true
	}
	return used, nil
}

// repair rebuilds a share this node should hold and cannot open, of every ring not
// retired. A share can become unopenable -- the at-rest key changed, the data
// directory came back from a backup -- and such a node silently answers nothing.
func (srv *server) repair(ctx context.Context) error {
	all, err := rings(srv.storage)
	if err != nil {
		return err
	}
	self := srv.self()
	var failures []error
	for _, r := range all {
		if !slices.Contains(r.GetPeers(), self) {
			continue
		}
		if _, err := srv.local.Get(ctx, r.GetId()); err == nil {
			continue
		}
		if err := srv.recoverShare(ctx, r); err != nil {
			failures = append(failures, fmt.Errorf("rebuilding this node's share of %s: %w", r.GetId(), err))
		}
	}
	return errors.Join(failures...)
}

// dropRetired deletes this node's shares of retired rings.
func (srv *server) dropRetired(ctx context.Context) error {
	paths, err := srv.storage.Keys(retiredPrefix)
	if err != nil {
		return err
	}
	var failures []error
	for _, p := range paths {
		id := strings.TrimPrefix(p, retiredPrefix)
		if _, err := srv.local.Get(ctx, id); err != nil {
			continue
		}
		failures = append(failures, srv.local.Delete(ctx, id))
	}
	return errors.Join(failures...)
}
