package registry

import (
	"context"
	"fmt"
	"io"

	"github.com/ipfs/boxo/blockservice"
	"github.com/ipfs/boxo/ipld/merkledag"
	ufsio "github.com/ipfs/boxo/ipld/unixfs/io"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/filetree"
)

// blocks is the node's DAG as the registry uses it: what it adds, fetches and reads.
// What it keeps it pins in its own name; it deletes nothing, which is the node's
// collector's to do.
type blocks struct {
	node peer.Node
	dag  *peer.DAGService
	pins peer.Pins

	// local reads only what this node holds: a block not here is an error, never a
	// fetch.
	local ipld.DAGService
}

func blocksOf(n peer.Node) (*blocks, error) {
	dag, err := n.DAG()
	if err != nil {
		return nil, fmt.Errorf("registry: its DAG: %w", err)
	}
	return &blocks{node: n, dag: dag, pins: n.Pins(), local: merkledag.NewDAGService(blockservice.New(dag.BlockStore(), nil))}, nil
}

// fetch fetches every block under root this node lacks, asking from first: the nodes
// the index says hold it, which are dialled rather than waited for. Each block is held
// from before it is asked for until the fetch ends; the caller holds root as a tree
// from before the fetch, which keeps the tree once it is whole.
func (b *blocks) fetch(ctx context.Context, root cid.Cid, from []libp2ppeer.ID) error {
	for _, p := range from {
		// One holder out of reach is the next one's to answer.
		b.node.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: p})
	}
	w := b.pins.Writing(b.dag)
	defer w.Release()
	return merkledag.FetchGraph(ctx, root, w)
}

// complete reports whether every block under root is here, each hashing to its cid;
// one that does not is deleted, to be fetched again.
func (b *blocks) complete(ctx context.Context, root cid.Cid) (bool, error) {
	stack := []cid.Cid{root}
	seen := map[cid.Cid]bool{}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[c] {
			continue
		}
		seen[c] = true
		block, err := b.dag.BlockStore().Get(ctx, c)
		if ipld.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		sum, err := c.Prefix().Sum(block.RawData())
		if err != nil {
			return false, err
		}
		if !sum.Equals(c) {
			if _, err := b.node.Rotted(ctx, c); err != nil {
				return false, fmt.Errorf("telling the node %s rotted: %w", c, err)
			}
			return false, nil
		}
		links, err := linksOf(c, block.RawData())
		if err != nil {
			return false, err
		}
		stack = append(stack, links...)
	}
	return true, nil
}

// read is the bytes under root, from the blocks here only: a tree's as a tar of its
// files.
func (b *blocks) read(ctx context.Context, root cid.Cid) (io.ReadCloser, error) {
	nd, err := b.local.Get(ctx, root)
	if err != nil {
		return nil, err
	}
	if filetree.IsTree(nd) {
		return filetree.Tar(ctx, b.local, nd), nil
	}
	return ufsio.NewDagReader(ctx, nd, b.local)
}

// linksOf is what a block links to: nothing for a raw leaf.
func linksOf(c cid.Cid, raw []byte) ([]cid.Cid, error) {
	if c.Prefix().Codec == cid.Raw {
		return nil, nil
	}
	nd, err := merkledag.DecodeProtobuf(raw)
	if err != nil {
		return nil, err
	}
	out := make([]cid.Cid, 0, len(nd.Links()))
	for _, l := range nd.Links() {
		out = append(out, l.Cid)
	}
	return out, nil
}
