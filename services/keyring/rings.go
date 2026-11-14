package keyring

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
)

// reconcile is one pass of the keyring's upkeep. Every node repairs the shares it
// should hold and drops those of retired rings; the leader also makes a ring when
// one is due and retires rings no stored key is encrypted to.
func (srv *server) reconcile(ctx context.Context) error {
	failures := []error{srv.repair(ctx), srv.dropRetired(ctx)}
	if srv.storage.Leading() {
		failures = append(failures, srv.ringIfDue(ctx), srv.retire())
	}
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
	members := srv.roster()
	if len(all) > 0 {
		newest := all[0]
		if slices.Equal(newest.GetMembers(), members) {
			srv.rememberRoster(members)
			if !srv.aged(ctx, newest) {
				return nil
			}
		} else if !srv.rememberRoster(members) {
			srv.wakeSoon()
			return nil
		}
	}
	last, err := epoch(srv.storage)
	if err != nil {
		return err
	}
	next := last + 1
	if err := srv.storage.Write(Write{Key: epochKey, Value: []byte(strconv.FormatUint(next, 10))}); err != nil {
		return fmt.Errorf("taking epoch %d: %w", next, err)
	}
	_, err = srv.generateRing(ctx, next, members)
	return err
}

// aged is whether ring is older than ringEvery, by when this node stored its share.
// A leader holding no share of the newest ring is not in it, so its roster
// differs and that is what makes the round.
func (srv *server) aged(ctx context.Context, r *keyringv2.StoredRing) bool {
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
func (srv *server) rememberRoster(members []string) bool {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	seen := slices.Equal(srv.lastRoster, members)
	srv.lastRoster = slices.Clone(members)
	return seen
}

// retire drops every ring but the newest that no stored key is encrypted to. A
// retired ring leaves a mark, so its members drop their shares on seeing the mark
// and never on missing a record they have not replicated yet.
func (srv *server) retire() error {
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

// ringsInUse is every ring some stored key version is encrypted to.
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
		if !slices.Contains(r.GetMembers(), self) {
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
