package kvdb

import (
	"context"

	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	ipld "github.com/ipfs/go-ipld-format"

	"github.com/taubyte/tau/p2p/peer"
)

// pinnedDAG is the node's DAG as one database uses it: each block it writes or
// fetches is pinned on the node in the database's name, one block a pin, since a
// block it writes holds links no decoder reads. Removing a block unpins it; the
// node's collector deletes what no pin keeps.
type pinnedDAG struct {
	*peer.DAGService
	pins peer.Pins
	ref  string
}

var (
	_ SessionDAGService = (*pinnedDAG)(nil)
	_ BlockWriter       = (*pinnedDAG)(nil)
	_ BlockRemover      = (*pinnedDAG)(nil)
	_ BlockLogger       = (*pinnedDAG)(nil)
	_ BlockSyncer       = syncedDAG{}
)

// newPinnedDAG is dag as the database at ref sees it, over store. Where store is
// the log the node writes its blocks and pins to, syncing store syncs them, in
// order; elsewhere they are synced apart.
func newPinnedDAG(dag *peer.DAGService, pins peer.Pins, ref string, store ds.Datastore) ipld.DAGService {
	d := &pinnedDAG{DAGService: dag, pins: pins, ref: ref}
	if dag.BlockLog() == store {
		return d
	}
	return syncedDAG{d}
}

func (d *pinnedDAG) pin(ctx context.Context, c cid.Cid) error {
	return d.pins.Pin(ctx, d.ref, c, peer.Block)
}

// WriteBlock pins b before it is stored: a pin of a block not here yet keeps it as
// it lands.
func (d *pinnedDAG) WriteBlock(ctx context.Context, b blocks.Block) error {
	if err := d.pin(ctx, b.Cid()); err != nil {
		return err
	}
	return d.DAGService.WriteBlock(ctx, b)
}

func (d *pinnedDAG) Add(ctx context.Context, nd ipld.Node) error {
	if err := d.pin(ctx, nd.Cid()); err != nil {
		return err
	}
	return d.DAGService.Add(ctx, nd)
}

func (d *pinnedDAG) AddMany(ctx context.Context, nds []ipld.Node) error {
	for _, nd := range nds {
		if err := d.pin(ctx, nd.Cid()); err != nil {
			return err
		}
	}
	return d.DAGService.AddMany(ctx, nds)
}

// Get reads c, here or fetched, and pins it.
func (d *pinnedDAG) Get(ctx context.Context, c cid.Cid) (ipld.Node, error) {
	return pinnedGet(ctx, d, d.DAGService, c)
}

func (d *pinnedDAG) GetMany(ctx context.Context, cids []cid.Cid) <-chan *ipld.NodeOption {
	return pinnedGetMany(ctx, d, d.DAGService, cids)
}

// ReadBlock reads c's block undecoded, here or fetched, and pins it.
func (d *pinnedDAG) ReadBlock(ctx context.Context, c cid.Cid) (blocks.Block, error) {
	held := d.pins.Hold(c, peer.Block)
	defer held.Release()
	b, err := d.DAGService.ReadBlock(ctx, c)
	if err != nil {
		return nil, err
	}
	return b, d.pinOnce(ctx, c)
}

// Session is a fetching session whose every block is pinned as it is read.
func (d *pinnedDAG) Session(ctx context.Context) ipld.NodeGetter {
	return pinnedGetter{d: d, get: d.DAGService.Session(ctx)}
}

func (d *pinnedDAG) Remove(ctx context.Context, c cid.Cid) error {
	return d.pins.Unpin(ctx, d.ref, c)
}

func (d *pinnedDAG) RemoveMany(ctx context.Context, cids []cid.Cid) error {
	return d.DeleteBlocks(ctx, cids)
}

// DeleteBlocks unpins each of cids. The node's collector deletes them once no pin
// keeps them.
func (d *pinnedDAG) DeleteBlocks(ctx context.Context, cids []cid.Cid) error {
	for _, c := range cids {
		if err := d.pins.Unpin(ctx, d.ref, c); err != nil {
			return err
		}
	}
	return nil
}

// syncedDAG is a database's view of the node's DAG over a store that is not the
// node's block log.
type syncedDAG struct{ *pinnedDAG }

// SyncBlocks makes every block written, and every pin, durable.
func (d syncedDAG) SyncBlocks(ctx context.Context) error {
	if err := d.pins.Sync(ctx); err != nil {
		return err
	}
	return d.BlockLog().Sync(ctx, ds.NewKey("/"))
}

// pinnedGetter is a session of the node's DAG whose blocks are pinned as they are
// read.
type pinnedGetter struct {
	d   *pinnedDAG
	get ipld.NodeGetter
}

func (g pinnedGetter) Get(ctx context.Context, c cid.Cid) (ipld.Node, error) {
	return pinnedGet(ctx, g.d, g.get, c)
}

func (g pinnedGetter) GetMany(ctx context.Context, cids []cid.Cid) <-chan *ipld.NodeOption {
	return pinnedGetMany(ctx, g.d, g.get, cids)
}

// pinnedGet holds c while it is read, here or fetched, then pins it, unless this
// database pins it already: a read of a block the database wrote costs one lookup.
func pinnedGet(ctx context.Context, d *pinnedDAG, get ipld.NodeGetter, c cid.Cid) (ipld.Node, error) {
	held := d.pins.Hold(c, peer.Block)
	defer held.Release()
	nd, err := get.Get(ctx, c)
	if err != nil {
		return nil, err
	}
	return nd, d.pinOnce(ctx, c)
}

func (d *pinnedDAG) pinOnce(ctx context.Context, c cid.Cid) error {
	pinned, err := d.pins.Pinned(ctx, d.ref, c)
	if err != nil || pinned {
		return err
	}
	return d.pin(ctx, c)
}

// pinnedGetMany holds every cid while they are read, and pins each as it arrives.
func pinnedGetMany(ctx context.Context, d *pinnedDAG, get ipld.NodeGetter, cids []cid.Cid) <-chan *ipld.NodeOption {
	held := make([]*peer.Held, len(cids))
	for i, c := range cids {
		held[i] = d.pins.Hold(c, peer.Block)
	}
	in := get.GetMany(ctx, cids)
	out := make(chan *ipld.NodeOption, len(cids))
	go func() {
		defer close(out)
		defer func() {
			for _, h := range held {
				h.Release()
			}
		}()
		for opt := range in {
			if opt.Err == nil {
				if err := d.pinOnce(ctx, opt.Node.Cid()); err != nil {
					opt = &ipld.NodeOption{Err: err}
				}
			}
			select {
			case out <- opt:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}
