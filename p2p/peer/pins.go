package peer

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"

	"github.com/ipfs/boxo/blockservice"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	"github.com/ipfs/go-datastore/query"
	ipld "github.com/ipfs/go-ipld-format"
)

// Kind is what a pin keeps of the node's blocks.
type Kind byte

const (
	// Tree keeps a root and every block its links reach.
	Tree Kind = 't'
	// Block keeps one block, whatever it links to: for blocks whose links no IPLD
	// decoder reads.
	Block Kind = 'b'
)

var pinsPrefix = datastore.NewKey("/pins")

// pinning is the node's record of what the things running on it keep of its blocks,
// and the lock its collector takes against every write and fetch: a lease holds it
// shared from a block's first write to the pin that keeps it, so no collection runs
// between the two.
type pinning struct {
	store datastore.Batching
	mu    sync.RWMutex

	heldMu sync.Mutex
	held   map[held]int
}

// held is a pin kept in memory only, by kind: one for the length of a read or a
// fetch, gone with the process that took it.
type held struct {
	c    cid.Cid
	kind Kind
}

// Held is a pin Hold took, until Release.
type Held struct {
	p    *pinning
	h    held
	once sync.Once
}

func (h *Held) Release() {
	h.once.Do(func() {
		h.p.heldMu.Lock()
		defer h.p.heldMu.Unlock()
		if h.p.held[h.h]--; h.p.held[h.h] <= 0 {
			delete(h.p.held, h.h)
		}
	})
}

// Hold keeps c, as kind says, until Release or the end of the process, whichever is
// first: for a read streaming blocks out, or a fetch before what it fetched is pinned
// for good. It is no pin a restart finds.
func (p Pins) Hold(c cid.Cid, kind Kind) *Held {
	p.p.mu.RLock()
	defer p.p.mu.RUnlock()
	p.p.heldMu.Lock()
	defer p.p.heldMu.Unlock()
	if p.p.held == nil {
		p.p.held = map[held]int{}
	}
	h := held{c: c, kind: kind}
	p.p.held[h]++
	return &Held{p: p.p, h: h}
}

// Pins is what one owner on a node keeps of the node's blocks. A pin is named by what
// it is for, so a block one owner keeps for two reasons stays until both let go, and
// a block two owners keep stays until neither does. Nothing but the node's collector
// deletes a block.
type Pins struct {
	p     *pinning
	owner string
}

// Lease holds the node's collector off until Release. Pin and Unpin on a lease take
// no lock of their own; Pins' do, so a lease's holder pins through the lease.
type Lease struct {
	pins Pins
	once sync.Once
}

// Lease holds the collector off: for writing or fetching blocks, then pinning them.
func (p Pins) Lease() *Lease {
	p.p.mu.RLock()
	return &Lease{pins: p}
}

func (l *Lease) Release() { l.once.Do(l.pins.p.mu.RUnlock) }

// Pin keeps c, as kind says, for ref. Pinning a root whose blocks are not here yet is
// how a fetch starts: what arrives under it is kept as it arrives.
func (l *Lease) Pin(ctx context.Context, ref string, c cid.Cid, kind Kind) error {
	if kind != Tree && kind != Block {
		return fmt.Errorf("peer: %q is no kind of pin", kind)
	}
	if err := l.pins.p.store.Put(ctx, pinKey(c, l.pins.owner, ref), []byte{byte(kind)}); err != nil {
		return fmt.Errorf("peer: pinning %s for %s: %w", c, ref, err)
	}
	return nil
}

// Unpin lets go of c for ref. A pin not held is no error.
func (l *Lease) Unpin(ctx context.Context, ref string, c cid.Cid) error {
	if err := l.pins.p.store.Delete(ctx, pinKey(c, l.pins.owner, ref)); err != nil {
		return fmt.Errorf("peer: unpinning %s for %s: %w", c, ref, err)
	}
	return nil
}

func (p Pins) Pin(ctx context.Context, ref string, c cid.Cid, kind Kind) error {
	l := p.Lease()
	defer l.Release()
	return l.Pin(ctx, ref, c, kind)
}

func (p Pins) Unpin(ctx context.Context, ref string, c cid.Cid) error {
	l := p.Lease()
	defer l.Release()
	return l.Unpin(ctx, ref, c)
}

// Pinned reports whether this owner keeps c for ref.
func (p Pins) Pinned(ctx context.Context, ref string, c cid.Cid) (bool, error) {
	return p.p.store.Has(ctx, pinKey(c, p.owner, ref))
}

// Sync makes every pin written so far durable.
func (p Pins) Sync(ctx context.Context) error {
	return p.p.store.Sync(ctx, pinsPrefix)
}

// pinKey is /pins/<cid>/<owner>/<ref>: one key per pin, the cid first so a
// collection reads every pin of a block together.
func pinKey(c cid.Cid, owner, ref string) datastore.Key {
	return pinsPrefix.ChildString(c.String()).ChildString(owner).ChildString(base64.RawURLEncoding.EncodeToString([]byte(ref)))
}

// Collected is what one collection did.
type Collected struct {
	Kept, Deleted int
}

// collect deletes every block of dag no pin keeps. A block a pin reaches that cannot
// be read, for another reason than not being here, stops it before it deletes
// anything.
func (p *pinning) collect(ctx context.Context, dag *DAGService) (Collected, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	kept, err := p.mark(ctx, dag)
	if err != nil {
		return Collected{}, err
	}
	keys, err := dag.bstore.AllKeysChan(ctx)
	if err != nil {
		return Collected{}, err
	}
	var out Collected
	for c := range keys {
		if _, ok := kept[string(c.Hash())]; ok {
			out.Kept++
			continue
		}
		if err := dag.bstore.DeleteBlock(ctx, c); err != nil {
			return out, fmt.Errorf("peer: deleting %s: %w", c, err)
		}
		out.Deleted++
	}
	return out, ctx.Err()
}

// marks is every block a pin keeps, by multihash, the store's own key whatever codec a
// cid names it with: true once a tree walk read the block and marked what it links to,
// false for a block kept only for itself.
type marks map[string]bool

// mark is every block a pin keeps.
func (p *pinning) mark(ctx context.Context, dag *DAGService) (marks, error) {
	res, err := p.store.Query(ctx, query.Query{Prefix: pinsPrefix.String()})
	if err != nil {
		return nil, err
	}
	defer res.Close()
	local := merkledag.NewDAGService(blockservice.New(dag.bstore, nil))
	kept := marks{}
	for r := range res.Next() {
		if r.Error != nil {
			return nil, r.Error
		}
		c, err := pinnedCid(r.Key)
		if err != nil {
			return nil, err
		}
		if len(r.Value) == 1 && Kind(r.Value[0]) == Block {
			if _, ok := kept[string(c.Hash())]; !ok {
				kept[string(c.Hash())] = false
			}
			continue
		}
		if err := walk(ctx, local, c, kept); err != nil {
			return nil, err
		}
	}
	p.heldMu.Lock()
	holds := make([]held, 0, len(p.held))
	for h := range p.held {
		holds = append(holds, h)
	}
	p.heldMu.Unlock()
	for _, h := range holds {
		if h.kind == Block {
			if _, ok := kept[string(h.c.Hash())]; !ok {
				kept[string(h.c.Hash())] = false
			}
			continue
		}
		if err := walk(ctx, local, h.c, kept); err != nil {
			return nil, err
		}
	}
	return kept, nil
}

func pinnedCid(key string) (cid.Cid, error) {
	rest := strings.TrimPrefix(key, pinsPrefix.String()+"/")
	s, _, _ := strings.Cut(rest, "/")
	return cid.Decode(s)
}

// walk marks root and every block under it, reading only what is here. A block not
// here yet is where a fetch has got to: the walk goes no further down it. What lies
// under a block that is missing for another reason (deleted as rotted) is fetched
// again with it.
func walk(ctx context.Context, local ipld.DAGService, root cid.Cid, kept marks) error {
	stack := []cid.Cid{root}
	for len(stack) > 0 {
		c := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if kept[string(c.Hash())] {
			continue
		}
		nd, err := local.Get(ctx, c)
		if ipld.IsNotFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("peer: reading %s under %s: %w", c, root, err)
		}
		kept[string(c.Hash())] = true
		for _, l := range nd.Links() {
			stack = append(stack, l.Cid)
		}
	}
	return nil
}

// rotted deletes c if the block held under it no longer hashes to it, read again
// under the collector's lock so a copy fetched since is not the one deleted.
func (p *pinning) rotted(ctx context.Context, dag *DAGService, c cid.Cid) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	b, err := dag.bstore.Get(ctx, c)
	if ipld.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sum, err := c.Prefix().Sum(b.RawData())
	if err != nil {
		return false, err
	}
	if sum.Equals(c) {
		return false, nil
	}
	return true, dag.bstore.DeleteBlock(ctx, c)
}
