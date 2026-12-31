package registry

import (
	"context"
	"errors"
	"sync"

	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"

	"github.com/taubyte/tau/p2p/peer"
)

// heldPrefix is where a node keeps, in its own store, the roots it holds.
const heldPrefix = "/held"

// heldPin is the reason the registry pins a root it holds.
const heldPin = "held"

// holdings is what this node holds, as it knows it itself: a root is pinned and
// written here, durably, before the index is told, and dropped from here and
// unpinned only after the index stopped naming this node. The index is what other
// nodes read; this is what the node's collector keeps, so a root is never let go of
// on an index this node has not caught up with.
type holdings struct {
	store ds.Batching
	pins  peer.Pins

	// writing is held to read by a hold or a drop, from its first write to its
	// last, and to write by settle, so settle never takes one half done for one a
	// crash left.
	writing *sync.RWMutex
}

func newHoldings(store ds.Batching, pins peer.Pins) holdings {
	return holdings{store: store, pins: pins, writing: &sync.RWMutex{}}
}

func heldKey(root cid.Cid) ds.Key { return ds.NewKey(heldPrefix).ChildString(root.String()) }

// hold records root as held here, durably, pinned first.
func (h holdings) hold(ctx context.Context, root cid.Cid) error {
	h.writing.RLock()
	defer h.writing.RUnlock()
	if err := h.pins.Pin(ctx, heldPin, root, peer.Tree); err != nil {
		return err
	}
	if err := h.pins.Sync(ctx); err != nil {
		return err
	}
	k := heldKey(root)
	if err := h.store.Put(ctx, k, nil); err != nil {
		return err
	}
	return h.store.Sync(ctx, k)
}

// drop forgets root as held here, then unpins it.
func (h holdings) drop(ctx context.Context, root cid.Cid) error {
	h.writing.RLock()
	defer h.writing.RUnlock()
	k := heldKey(root)
	if err := h.store.Delete(ctx, k); err != nil {
		return err
	}
	if err := h.store.Sync(ctx, k); err != nil {
		return err
	}
	return h.pins.Unpin(ctx, heldPin, root)
}

func (h holdings) has(ctx context.Context, root cid.Cid) (bool, error) {
	return h.store.Has(ctx, heldKey(root))
}

// all is every root held here.
func (h holdings) all(ctx context.Context) (map[cid.Cid]bool, error) {
	res, err := h.store.Query(ctx, query.Query{Prefix: heldPrefix, KeysOnly: true})
	if err != nil {
		return nil, err
	}
	defer res.Close()
	out := map[cid.Cid]bool{}
	for r := range res.Next() {
		if r.Error != nil {
			return nil, r.Error
		}
		root, err := cid.Decode(ds.RawKey(r.Key).BaseNamespace())
		if err != nil {
			return nil, errors.Join(errors.New("registry: a root held here is not a cid"), err)
		}
		out[root] = true
	}
	return out, nil
}

// settle makes the registry's pins on the node the roots held here: a pin whose
// row is gone is let go of, and a row with no pin is pinned. A crash between a
// hold's pin and its row, or a drop's row and its pin, leaves one without the other.
func (h holdings) settle(ctx context.Context) error {
	h.writing.Lock()
	defer h.writing.Unlock()
	rows, err := h.all(ctx)
	if err != nil {
		return err
	}
	pins, err := h.pins.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pins {
		if p.Ref != heldPin {
			continue
		}
		if rows[p.Cid] {
			delete(rows, p.Cid)
			continue
		}
		errs = append(errs, h.pins.Unpin(ctx, heldPin, p.Cid))
	}
	for root := range rows {
		errs = append(errs, h.pins.Pin(ctx, heldPin, root, peer.Tree))
	}
	return errors.Join(errs...)
}
