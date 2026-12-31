package storage

import (
	"context"
	"fmt"
	"io"

	"github.com/ipfs/boxo/ipld/merkledag"
	ufsio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/go-cid"
	ds "github.com/ipfs/go-datastore"
	ipld "github.com/ipfs/go-ipld-format"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/peer"
)

// peerBytes is a node's DAG as this service keeps bytes in it: what it keeps it pins
// in its own name, and it deletes nothing, which is the node's collector's to do.
type peerBytes struct {
	peer.Node
	dag  *peer.DAGService
	pins peer.Pins
}

// bytesOf is n's DAG as this service keeps bytes in it.
func bytesOf(n peer.Node) (peerBytes, error) {
	dag, err := n.DAG()
	if err != nil {
		return peerBytes{}, fmt.Errorf("storage: its DAG: %w", err)
	}
	return peerBytes{Node: n, dag: dag, pins: n.Pins()}, nil
}

var _ Bytes = peerBytes{}

func (b peerBytes) Add(ctx context.Context, content io.Reader) (stored, error) {
	counted := &countingReader{r: content}
	w := b.pins.Writing(b.dag)
	root, err := w.AddFile(ctx, counted)
	if err != nil {
		w.Release()
		return stored{}, err
	}
	return stored{root: root.Cid(), size: counted.n, held: w.Keep(root.Cid(), peer.Tree)}, nil
}

func (b peerBytes) Fetch(ctx context.Context, root cid.Cid, from libp2ppeer.ID) (stored, error) {
	// The writer is who has every block, so it is asked first rather than found.
	if err := b.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: from}); err != nil {
		return stored{}, fmt.Errorf("reaching %s: %w", from, err)
	}
	w := b.pins.Writing(b.dag)
	if err := walk(ctx, sound{peerBytes: b, NodeGetter: w.Session(ctx)}, root); err != nil {
		w.Release()
		return stored{}, err
	}
	return stored{root: root, held: w.Keep(root, peer.Tree)}, nil
}

func (b peerBytes) Pin(ctx context.Context, ref string, root cid.Cid) error {
	return b.pins.Pin(ctx, ref, root, peer.Tree)
}

func (b peerBytes) Unpin(ctx context.Context, ref string, root cid.Cid) error {
	return b.pins.Unpin(ctx, ref, root)
}

func (b peerBytes) Pinned(ctx context.Context) (map[string]cid.Cid, error) {
	pins, err := b.pins.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]cid.Cid, len(pins))
	for _, p := range pins {
		out[p.Ref] = p.Cid
	}
	return out, nil
}

// sound reads a block through a session once the copy here, if any, hashes to its
// cid: one that rotted is reported to the node, which deletes it, and is fetched
// again. A blockstore hands back what it holds without checking it, and a copy that
// rotted would otherwise be kept again by the very fetch that was to replace it.
type sound struct {
	peerBytes
	ipld.NodeGetter
}

func (s sound) Get(ctx context.Context, c cid.Cid) (ipld.Node, error) {
	if _, err := s.Rotted(ctx, c); err != nil {
		return nil, err
	}
	return s.NodeGetter.Get(ctx, c)
}

func (s sound) GetMany(ctx context.Context, cids []cid.Cid) <-chan *ipld.NodeOption {
	for _, c := range cids {
		if _, err := s.Rotted(ctx, c); err != nil {
			out := make(chan *ipld.NodeOption, 1)
			out <- &ipld.NodeOption{Err: err}
			close(out)
			return out
		}
	}
	return s.NodeGetter.GetMany(ctx, cids)
}

// Sync makes every block this node stored, and every pin, durable.
func (b peerBytes) Sync(ctx context.Context) error {
	if err := b.dag.BlockLog().Sync(ctx, ds.NewKey("/")); err != nil {
		return err
	}
	return b.pins.Sync(ctx)
}

// Read reads every block through sound: what it returns hashes to root, a block that
// rotted here is fetched again, and one not here is fetched. What it reads is held
// until it is closed.
func (b peerBytes) Read(ctx context.Context, root cid.Cid) (io.ReadSeekCloser, error) {
	held := b.pins.Hold(root, peer.Tree)
	get := sound{peerBytes: b, NodeGetter: b.dag.Session(ctx)}
	nd, err := get.Get(ctx, root)
	if err != nil {
		held.Release()
		return nil, err
	}
	r, err := ufsio.NewDagReader(ctx, nd, get)
	if err != nil {
		held.Release()
		return nil, err
	}
	return heldReader{DagReader: r, held: held}, nil
}

// heldReader lets go of what it read once closed.
type heldReader struct {
	ufsio.DagReader
	held *peer.Held
}

func (r heldReader) Close() error {
	defer r.held.Release()
	return r.DagReader.Close()
}

func (b peerBytes) Has(ctx context.Context, c cid.Cid) (bool, error) {
	return b.dag.HasBlock(ctx, c)
}

// Links reads only this node's copy: a block not here is an error, never a fetch.
func (b peerBytes) Links(ctx context.Context, c cid.Cid) ([]cid.Cid, error) {
	block, err := b.dag.BlockStore().Get(ctx, c)
	if err != nil {
		return nil, err
	}
	if c.Prefix().Codec == cid.Raw {
		return nil, nil
	}
	nd, err := merkledag.DecodeProtobufBlock(block)
	if err != nil {
		return nil, err
	}
	out := make([]cid.Cid, 0, len(nd.Links()))
	for _, l := range nd.Links() {
		out = append(out, l.Cid)
	}
	return out, nil
}

func (b peerBytes) Block(ctx context.Context, c cid.Cid) ([]byte, error) {
	block, err := b.dag.BlockStore().Get(ctx, c)
	if ipld.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s", ErrNotHeld, c)
	}
	if err != nil {
		return nil, err
	}
	return block.RawData(), nil
}

// walk reads every block under root through get, which fetches what is not here
// when it is a session.
func walk(ctx context.Context, get ipld.NodeGetter, root cid.Cid) error {
	seen := map[cid.Cid]bool{}
	stack := []cid.Cid{root}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[c] {
			continue
		}
		seen[c] = true
		nd, err := get.Get(ctx, c)
		if err != nil {
			return fmt.Errorf("reading %s: %w", c, err)
		}
		for _, l := range nd.Links() {
			stack = append(stack, l.Cid)
		}
	}
	return nil
}

type countingReader struct {
	r io.Reader
	n uint64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += uint64(n)
	return n, err
}
