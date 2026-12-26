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
)

// blocks is the registry's own DAG on its node: what it adds, fetches, reads and
// sweeps. Nothing but the registry writes to it.
type blocks struct {
	node peer.Node
	dag  *peer.DAGService

	// local reads only what this node holds: a block not here is an error, never a
	// fetch.
	local ipld.DAGService
}

func blocksOf(n peer.Node) (*blocks, error) {
	dag, err := n.DAG()
	if err != nil {
		return nil, fmt.Errorf("registry: its DAG: %w", err)
	}
	return &blocks{node: n, dag: dag, local: merkledag.NewDAGService(blockservice.New(dag.BlockStore(), nil))}, nil
}

// add keeps content, and is its root.
func (b *blocks) add(ctx context.Context, content io.Reader) (cid.Cid, error) {
	nd, err := b.dag.AddFile(ctx, content, nil)
	if err != nil {
		return cid.Undef, err
	}
	return nd.Cid(), nil
}

// fetch fetches every block under root this node lacks, asking from first: the nodes
// the index says hold it, which are dialled rather than waited for.
func (b *blocks) fetch(ctx context.Context, root cid.Cid, from []libp2ppeer.ID) error {
	for _, p := range from {
		// One holder out of reach is the next one's to answer.
		b.node.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: p})
	}
	return merkledag.FetchGraph(ctx, root, b.dag)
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
			if err := b.dag.DeleteBlocks(ctx, []cid.Cid{c}); err != nil {
				return false, fmt.Errorf("deleting %s, which rotted: %w", c, err)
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
	if isTree(nd) {
		return treeTar(ctx, b.local, nd), nil
	}
	return ufsio.NewDagReader(ctx, nd, b.local)
}

// sweep deletes every block here that no root in keep reaches. Blocks are marked by
// their multihash, which is all a blockstore keys them by: it lists them as raw
// cids, whatever codec linked them.
func (b *blocks) sweep(ctx context.Context, keep []cid.Cid) (int, error) {
	marked := map[string]bool{}
	stack := append([]cid.Cid(nil), keep...)
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if marked[string(c.Hash())] {
			continue
		}
		marked[string(c.Hash())] = true
		block, err := b.dag.BlockStore().Get(ctx, c)
		if ipld.IsNotFound(err) {
			continue
		}
		if err != nil {
			return 0, err
		}
		links, err := linksOf(c, block.RawData())
		if err != nil {
			return 0, err
		}
		stack = append(stack, links...)
	}
	all, err := b.dag.BlockStore().AllKeysChan(ctx)
	if err != nil {
		return 0, err
	}
	var gone []cid.Cid
	for c := range all {
		if !marked[string(c.Hash())] {
			gone = append(gone, c)
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(gone) == 0 {
		return 0, nil
	}
	return len(gone), b.dag.DeleteBlocks(ctx, gone)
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
