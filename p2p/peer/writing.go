package peer

import (
	"context"
	"io"
	"sync"

	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
)

// Writing is the node's DAG as one write sees it: each block it adds is held from
// before it is stored, and each it reads from before it is asked for, until the
// write ends, with a pin (Pin), a hold (Keep) or neither (Release). A fetch is a
// write: a block arriving from the network is stored with no hold of its own, so a
// collection marking before the block above it had arrived would take it, as it
// would take one already here that nothing kept. A collection running meanwhile
// keeps what the write wrote or read so far, and the write never waits for one
// longer than one block.
type Writing struct {
	ipld.DAGService
	dag  *DAGService
	pins Pins

	mu   sync.Mutex
	held []*Held
}

// Writing starts a write in this owner's name, on dag, the node's DAG.
func (p Pins) Writing(dag *DAGService) *Writing {
	return &Writing{DAGService: dag, dag: dag, pins: p}
}

func (w *Writing) hold(c cid.Cid) {
	h := w.pins.Hold(c, Block)
	w.mu.Lock()
	w.held = append(w.held, h)
	w.mu.Unlock()
}

func (w *Writing) Add(ctx context.Context, nd ipld.Node) error {
	w.hold(nd.Cid())
	return w.dag.Add(ctx, nd)
}

func (w *Writing) AddMany(ctx context.Context, nds []ipld.Node) error {
	for _, nd := range nds {
		w.hold(nd.Cid())
	}
	return w.dag.AddMany(ctx, nds)
}

// WriteBlock stores b as the DAG's WriteBlock does.
func (w *Writing) WriteBlock(ctx context.Context, b blocks.Block) error {
	w.hold(b.Cid())
	return w.dag.WriteBlock(ctx, b)
}

// AddFile adds r as the DAG's AddFile does, its blocks held as they are written.
func (w *Writing) AddFile(ctx context.Context, r io.Reader) (ipld.Node, error) {
	return addFile(w, r)
}

// Get reads c, here or fetched.
func (w *Writing) Get(ctx context.Context, c cid.Cid) (ipld.Node, error) {
	return heldGetter{w: w, get: w.dag}.Get(ctx, c)
}

func (w *Writing) GetMany(ctx context.Context, cids []cid.Cid) <-chan *ipld.NodeOption {
	return heldGetter{w: w, get: w.dag}.GetMany(ctx, cids)
}

// Session is a fetching session of the write.
func (w *Writing) Session(ctx context.Context) ipld.NodeGetter {
	return heldGetter{w: w, get: w.dag.Session(ctx)}
}

// heldGetter reads for a write, holding each block before it asks for it.
type heldGetter struct {
	w   *Writing
	get ipld.NodeGetter
}

func (g heldGetter) Get(ctx context.Context, c cid.Cid) (ipld.Node, error) {
	g.w.hold(c)
	return g.get.Get(ctx, c)
}

func (g heldGetter) GetMany(ctx context.Context, cids []cid.Cid) <-chan *ipld.NodeOption {
	for _, c := range cids {
		g.w.hold(c)
	}
	return g.get.GetMany(ctx, cids)
}

// Pin pins c for ref, then lets go of what the write held.
func (w *Writing) Pin(ctx context.Context, ref string, c cid.Cid, kind Kind) error {
	if err := w.pins.Pin(ctx, ref, c, kind); err != nil {
		return err
	}
	w.Release()
	return nil
}

// Keep holds c in memory, as Hold does, then lets go of what the write held.
func (w *Writing) Keep(c cid.Cid, kind Kind) *Held {
	h := w.pins.Hold(c, kind)
	w.Release()
	return h
}

// Release lets go of every block the write held. Idempotent.
func (w *Writing) Release() {
	w.mu.Lock()
	held := w.held
	w.held = nil
	w.mu.Unlock()
	for _, h := range held {
		h.Release()
	}
}
