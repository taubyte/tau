package peer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/boxo/blockservice"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

// GAUNTLET, HISTORY: owners on one node write and fetch DAGs that share blocks, pin
// and unpin them, while the node collects by itself and as fast as it can besides.
// Each owner checks what the contract promises it while it keeps a DAG: the DAG is
// whole here from its pin until its unpin, a fact that stays true for as long as the
// pin does. At the end, with every owner stopped, one collection leaves exactly the
// blocks the pins left keep. The fetches cross the run's network, so the run is the
// same under every TAU_FAULTS profile; a fetch the network lost lets go of what it
// had and keeps nothing.
func TestGauntletPinnedDAGsStayWholeWhileTheNodeCollects(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	here, there := mn.Mock(ctx), mn.Mock(ctx)
	t.Cleanup(func() { here.Close(); there.Close() })
	require.NoError(t, mn.LinkAll())

	contents := sharedContents()
	theirs, err := there.DAG()
	require.NoError(t, err)
	var roots []cid.Cid
	for i, c := range contents {
		w := there.Pins().Writing(theirs)
		nd, err := w.AddFile(ctx, bytes.NewReader(c))
		require.NoError(t, err)
		require.NoError(t, w.Pin(ctx, fmt.Sprint("content ", i), nd.Cid(), peer.Tree))
		roots = append(roots, nd.Cid())
	}

	dag, err := here.DAG()
	require.NoError(t, err)
	local := merkledag.NewDAGService(blockservice.New(dag.BlockStore(), nil))

	h := &history{node: here, from: there.ID(), dag: dag, local: local, contents: contents, roots: roots, kept: map[string]cid.Cid{}}
	stop := make(chan struct{})
	var (
		collections atomic.Int64
		collecting  sync.WaitGroup
		collectErr  error
	)
	collecting.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, collectErr = here.Collect(ctx); collectErr != nil {
				return
			}
			collections.Add(1)
		}
	})

	const owners = 4
	errs := make([]error, owners)
	var working sync.WaitGroup
	for o := range owners {
		working.Go(func() { errs[o] = h.owner(ctx, o) })
	}
	working.Wait()
	close(stop)
	collecting.Wait()
	require.NoError(t, errors.Join(errs...))
	require.NoError(t, collectErr)
	t.Logf("%d written, %d fetched, %d fetches lost, %d kept, %d collections", h.wrote.Load(), h.pulled.Load(), h.lost.Load(), len(h.kept), collections.Load())
	require.Positive(t, collections.Load())
	require.Positive(t, h.wrote.Load())

	_, err = here.Collect(ctx)
	require.NoError(t, err)
	want := map[string]bool{}
	for _, root := range h.kept {
		all, err := whole(ctx, local, root)
		require.NoError(t, err, "a DAG pinned to the end is whole")
		for _, c := range all {
			want[string(c.Hash())] = true
		}
	}
	keys, err := dag.BlockStore().AllKeysChan(ctx)
	require.NoError(t, err)
	got := map[string]bool{}
	for c := range keys {
		got[string(c.Hash())] = true
	}
	require.Equal(t, len(want), len(got), "a collection with every owner stopped leaves exactly what the pins left keep")
	require.True(t, maps.Equal(want, got))
}

// history is one run: the node its owners keep blocks on, the node they fetch from,
// and what they did.
type history struct {
	node     peer.Node
	from     libp2ppeer.ID
	dag      *peer.DAGService
	local    ipld.DAGService
	contents [][]byte
	roots    []cid.Cid

	mu   sync.Mutex
	kept map[string]cid.Cid

	wrote, pulled, lost atomic.Int64
}

const rounds = 12

// owner is one owner's run: each round it writes or fetches a DAG and pins it,
// checks it is whole, waits, checks again, and unpins it or keeps it to the end.
func (h *history) owner(ctx context.Context, o int) error {
	pins := h.node.Pins()
	rng := rand.New(rand.NewPCG(uint64(o), 1))
	for r := range rounds {
		ref := fmt.Sprintf("owner %d round %d", o, r)
		k := rng.IntN(len(h.contents))
		root := h.roots[k]
		if rng.IntN(2) == 0 {
			w := pins.Writing(h.dag)
			nd, err := w.AddFile(ctx, bytes.NewReader(h.contents[k]))
			if err != nil {
				return err
			}
			if !nd.Cid().Equals(root) {
				return fmt.Errorf("content %d added as %s, not %s", k, nd.Cid(), root)
			}
			if err := w.Pin(ctx, ref, root, peer.Tree); err != nil {
				return err
			}
			h.wrote.Add(1)
		} else {
			w := pins.Writing(h.dag)
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			h.node.Host().Connect(fctx, libp2ppeer.AddrInfo{ID: h.from})
			err := merkledag.FetchGraph(fctx, root, w)
			cancel()
			if err != nil {
				w.Release()
				h.lost.Add(1)
				continue
			}
			if err := w.Pin(ctx, ref, root, peer.Tree); err != nil {
				return err
			}
			h.pulled.Add(1)
		}
		if _, err := whole(ctx, h.local, root); err != nil {
			return fmt.Errorf("%s: a DAG just pinned is not whole: %w%s", ref, err, h.listed(ctx, err))
		}
		time.Sleep(time.Duration(rng.IntN(20)) * time.Millisecond)
		if _, err := whole(ctx, h.local, root); err != nil {
			return fmt.Errorf("%s: a DAG still pinned is not whole: %w%s", ref, err, h.listed(ctx, err))
		}
		if rng.IntN(3) == 0 {
			h.mu.Lock()
			h.kept[ref] = root
			h.mu.Unlock()
			continue
		}
		if err := pins.Unpin(ctx, ref, root); err != nil {
			return err
		}
	}
	return nil
}

// listed says whether the store still lists the block err found missing: a block
// deleted is not listed, one the store fails to read is.
func (h *history) listed(ctx context.Context, err error) string {
	var missing ipld.ErrNotFound
	if !errors.As(err, &missing) {
		return ""
	}
	keys, err := h.dag.BlockStore().AllKeysChan(ctx)
	if err != nil {
		return fmt.Sprintf(" (listing the store: %v)", err)
	}
	listed := false
	for c := range keys {
		listed = listed || string(c.Hash()) == string(missing.Cid.Hash())
	}
	has, err := h.dag.BlockStore().Has(ctx, missing.Cid)
	return fmt.Sprintf(" (the store lists it: %t, has it: %t %v)", listed, has, err)
}

// whole is every block under root, each read from the node's own store.
func whole(ctx context.Context, local ipld.DAGService, root cid.Cid) ([]cid.Cid, error) {
	var all []cid.Cid
	seen := cid.NewSet()
	err := merkledag.Walk(ctx, merkledag.GetLinksWithDAG(local), root, func(c cid.Cid) bool {
		if !seen.Visit(c) {
			return false
		}
		all = append(all, c)
		return true
	})
	return all, err
}

// sharedContents are files whose blocks overlap: each is two of four pieces, each
// piece one block, so each piece's block is under two files.
func sharedContents() [][]byte {
	const piece = 256 << 10
	pieces := make([][]byte, 4)
	for i := range pieces {
		pieces[i] = bytes.Repeat([]byte{byte('a' + i)}, piece)
	}
	var out [][]byte
	for i := range pieces {
		out = append(out, slices.Concat(pieces[i], pieces[(i+1)%len(pieces)], []byte(fmt.Sprint(i))))
	}
	return out
}
