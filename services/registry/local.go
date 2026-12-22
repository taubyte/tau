package registry

import (
	"context"
	"errors"

	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"
)

// heldPrefix is where a node keeps, in its own store, the roots it holds.
const heldPrefix = "/held"

// holdings is what this node holds, as it knows it itself: a root is written here,
// durably, before the index is told, and dropped from here only after the index
// stopped naming this node. The index is what other nodes read; this is what the
// sweep keeps, so a sweep never trusts an index this node has not caught up with.
type holdings struct {
	store ds.Batching
}

func heldKey(root cid.Cid) ds.Key { return ds.NewKey(heldPrefix).ChildString(root.String()) }

// hold records root as held here, durably.
func (h holdings) hold(ctx context.Context, root cid.Cid) error {
	k := heldKey(root)
	if err := h.store.Put(ctx, k, nil); err != nil {
		return err
	}
	return h.store.Sync(ctx, k)
}

// drop forgets root as held here.
func (h holdings) drop(ctx context.Context, root cid.Cid) error {
	k := heldKey(root)
	if err := h.store.Delete(ctx, k); err != nil {
		return err
	}
	return h.store.Sync(ctx, k)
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
