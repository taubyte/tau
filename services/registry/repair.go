package registry

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/ipfs/go-cid"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/pkg/rendezvous"
)

// The repair. Each pass reads the index and this node's own holdings, and for each
// root an artifact names puts this node where rendezvous over the registry nodes
// says: it fetches a root it should hold from the nodes holding it, and lets go of
// one it should not once every node that should holds it, each of those asked
// rather than taken from an index this node may not have caught up with. A root no
// artifact names any more is let go wherever it is. The fewest-held go first, and a
// change to the index ends a pass after the fetch it interrupted, so a new keep is
// placed before a backlog.
//
// Then a sweep deletes every block no root this node holds or streams reaches. Every
// Verify, the pass first checks each block of what this node holds, deleting what
// rotted, and fetches what that left missing.

// repairs runs passes until the registry closes: at once, at each change of the
// index, and every Repair otherwise, as discovery may have found or lost a node.
func (s *server) repairs() {
	defer s.wg.Done()
	tick := time.NewTicker(s.timing.Repair)
	defer tick.Stop()
	var verified time.Time
	for {
		verify := s.h.Now().Sub(verified) >= s.timing.Verify
		again, err := s.repair(s.ctx, verify)
		if s.ctx.Err() != nil {
			return
		}
		if err != nil {
			logger.Warnf("repair: %v", err)
		} else if verify {
			verified = s.h.Now()
		}
		if again {
			continue
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.changed.wake:
		case <-tick.C:
		}
	}
}

// placement is the registry nodes discovery finds, this one among them.
func (s *server) placement() []rendezvous.Peer {
	out := []rendezvous.Peer{{ID: s.self.String(), Accepts: true}}
	for _, id := range s.peers.Known() {
		if id != s.self {
			out = append(out, rendezvous.Peer{ID: id.String(), Accepts: true})
		}
	}
	return out
}

// repair is one pass; again is a change to the index having ended it early.
func (s *server) repair(ctx context.Context, verify bool) (again bool, err error) {
	region, err := s.region.Settings(ctx)
	if err != nil {
		return false, fmt.Errorf("the region's settings: %w", err)
	}
	changed := s.changed.next()
	roots, err := s.index.roots(ctx)
	if err != nil {
		return false, err
	}
	here, err := s.local.all(ctx)
	if err != nil {
		return false, err
	}
	peers, self := s.placement(), s.self.String()
	replicas := max(1, region.RegistryReplicas)
	slices.SortStableFunc(roots, func(a, b rooted) int { return cmp.Compare(len(a.holders), len(b.holders)) })

	var errs []error
	known := map[cid.Cid]bool{}
	// A sweep reads every block here, so it runs when a pass let something go, and
	// with each verification, which also frees what a keep that broke off left.
	freed := verify
	for _, r := range roots {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		root, err := cid.Decode(r.cid)
		if err != nil {
			errs = append(errs, fmt.Errorf("the index names %q, which is not a cid: %w", r.cid, err))
			continue
		}
		known[root] = true
		have := here[root]
		if have && verify {
			if have, err = s.sound(ctx, root); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		desired := rendezvous.Desired(r.cid, peers, replicas)
		want := r.named && slices.Contains(desired, self)
		marked := slices.Contains(r.holders, self)
		switch {
		case want && !have:
			if err := s.take(ctx, root, r.holders); err != nil {
				errs = append(errs, err)
			}
			select {
			case <-changed:
				return true, errors.Join(errs...)
			default:
			}
		case have && !want && !s.pinnedNow(root) && (r.named && s.heldByAll(ctx, root, desired) || !r.named && s.unnamed(ctx, r.cid)):
			if err := s.release(ctx, root, marked); err != nil {
				errs = append(errs, err)
			} else {
				freed = true
			}
		case have && !marked:
			// Held and not said: a mark lost to a leader change, or one this node let
			// go of and took back.
			errs = append(errs, s.hold(ctx, root, true))
		case !have && marked:
			// Said and not held: a copy that rotted, or one gone with the disk.
			errs = append(errs, s.hold(ctx, root, false))
		}
	}
	// A ROOT HELD HERE THE INDEX HAS NOT HEARD OF is a keep that stopped before it
	// was recorded, or one this node's index has not caught up with. Said, it is let
	// go a pass later if no artifact names it.
	for root := range here {
		if !known[root] {
			errs = append(errs, s.hold(ctx, root, true))
		}
	}
	if freed {
		errs = append(errs, s.sweep(ctx))
	}
	return false, errors.Join(errs...)
}

// sound reports whether this node still holds every block of root, forgetting it as
// held when it does not.
func (s *server) sound(ctx context.Context, root cid.Cid) (bool, error) {
	ok, err := s.blocks.complete(ctx, root)
	if err != nil || ok {
		return ok, err
	}
	logger.Warnf("%s is missing blocks here, to be fetched again", root)
	return false, s.local.drop(ctx, root)
}

// take fetches root from the nodes the index says hold it and holds it here.
func (s *server) take(ctx context.Context, root cid.Cid, holders []string) error {
	var from []libp2ppeer.ID
	for _, h := range holders {
		if id, err := libp2ppeer.Decode(h); err == nil && id != s.self {
			from = append(from, id)
		}
	}
	if len(from) == 0 {
		return fmt.Errorf("%s is held by no other node to fetch it from", root)
	}
	s.writing.RLock()
	defer s.writing.RUnlock()
	ctx, cancel := context.WithTimeout(ctx, s.timing.Fetch)
	defer cancel()
	if err := s.blocks.fetch(ctx, root, from); err != nil {
		return fmt.Errorf("fetching %s: %w", root, err)
	}
	if err := s.local.hold(ctx, root); err != nil {
		return err
	}
	return s.hold(ctx, root, true)
}

// unnamed reports whether no artifact names root, asked once more after its pin was
// found gone. The pass read the index before it looked at the pin, and a keep lets
// its pin go only once this node's index names what it kept, so what the pass read
// can predate a record the index now has.
func (s *server) unnamed(ctx context.Context, root string) bool {
	named, err := s.index.names(ctx, root)
	return err == nil && !named
}

// heldByAll reports whether every node desired, this one aside, answers that it
// holds root itself.
func (s *server) heldByAll(ctx context.Context, root cid.Cid, desired []string) bool {
	for _, d := range desired {
		id, err := libp2ppeer.Decode(d)
		if err != nil {
			return false
		}
		if id != s.self && !s.holds(ctx, id, root) {
			return false
		}
	}
	return true
}

// holds asks the node at id whether it holds root itself: its copy answers its first
// chunk, and a node holding none answers NotFound.
func (s *server) holds(ctx context.Context, id libp2ppeer.ID, root cid.Cid) bool {
	remote, err := s.reach.At(id)
	if err != nil {
		return false
	}
	defer remote.Close()
	r, err := remote.Here(ctx, root.String())
	if err != nil {
		return false
	}
	r.Close()
	return true
}

// release lets go of root here: the index stops naming this node first, then this
// node forgets it, and the sweep frees its blocks.
func (s *server) release(ctx context.Context, root cid.Cid, marked bool) error {
	if marked {
		if err := s.hold(ctx, root, false); err != nil {
			return err
		}
	}
	return s.local.drop(ctx, root)
}

func (s *server) pinnedNow(root cid.Cid) bool {
	s.pinMu.Lock()
	defer s.pinMu.Unlock()
	return s.pinned[root] > 0
}

// sweep deletes every block that neither a root held here nor one a read streams
// reaches. Nothing writes blocks meanwhile.
func (s *server) sweep(ctx context.Context) error {
	s.writing.Lock()
	defer s.writing.Unlock()
	here, err := s.local.all(ctx)
	if err != nil {
		return err
	}
	keep := make([]cid.Cid, 0, len(here))
	for root := range here {
		keep = append(keep, root)
	}
	s.pinMu.Lock()
	for root := range s.pinned {
		keep = append(keep, root)
	}
	s.pinMu.Unlock()
	n, err := s.blocks.sweep(ctx, keep)
	if n > 0 {
		logger.Debugf("swept %d blocks", n)
	}
	return err
}
