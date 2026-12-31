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

// pinning is the node's record of what the things running on it keep of its blocks:
// pins, written to the node's store, and holds, kept in memory. A collection takes mu
// to write while it marks and sweeps; a hold or a pin takes it to read while it is
// recorded, so each lands wholly before a collection or wholly after one.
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

// Pin keeps c, as kind says, for ref. What is not here yet of it is kept as it
// arrives. A pin written while a collection runs waits for it to end, so what the
// caller wants kept must be held (Hold, Writing) until the pin is written.
func (p Pins) Pin(ctx context.Context, ref string, c cid.Cid, kind Kind) error {
	if kind != Tree && kind != Block {
		return fmt.Errorf("peer: %q is no kind of pin", kind)
	}
	p.p.mu.RLock()
	defer p.p.mu.RUnlock()
	if err := p.p.store.Put(ctx, pinKey(c, p.owner, ref), []byte{byte(kind)}); err != nil {
		return fmt.Errorf("peer: pinning %s for %s: %w", c, ref, err)
	}
	return nil
}

// Unpin lets go of c for ref. A pin not held is no error.
func (p Pins) Unpin(ctx context.Context, ref string, c cid.Cid) error {
	if err := p.p.store.Delete(ctx, pinKey(c, p.owner, ref)); err != nil {
		return fmt.Errorf("peer: unpinning %s for %s: %w", c, ref, err)
	}
	return nil
}

// Pinned reports whether this owner keeps c for ref.
func (p Pins) Pinned(ctx context.Context, ref string, c cid.Cid) (bool, error) {
	return p.p.store.Has(ctx, pinKey(c, p.owner, ref))
}

// Pin is one pin an owner holds: what it keeps, for what reason.
type Pin struct {
	Ref  string
	Cid  cid.Cid
	Kind Kind
}

// List is every pin this owner holds, for an owner to check against its own records.
func (p Pins) List(ctx context.Context) ([]Pin, error) {
	res, err := p.p.store.Query(ctx, query.Query{Prefix: pinsPrefix.String()})
	if err != nil {
		return nil, err
	}
	defer res.Close()
	var out []Pin
	for r := range res.Next() {
		if r.Error != nil {
			return nil, r.Error
		}
		parts := strings.Split(strings.TrimPrefix(r.Key, pinsPrefix.String()+"/"), "/")
		if len(parts) != 3 || parts[1] != p.owner {
			continue
		}
		c, err := cid.Decode(parts[0])
		if err != nil {
			return nil, fmt.Errorf("peer: a pin of %q: %w", parts[0], err)
		}
		ref, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return nil, fmt.Errorf("peer: a pin of %s: %w", c, err)
		}
		var kind Kind
		if len(r.Value) == 1 {
			kind = Kind(r.Value[0])
		}
		out = append(out, Pin{Ref: string(ref), Cid: c, Kind: kind})
	}
	return out, nil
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

// rotted deletes c if the block held under it no longer hashes to it. A block that
// does is the common answer and takes no lock; one that does not is read again under
// the collector's lock, so a copy fetched since is not the one deleted.
func (p *pinning) rotted(ctx context.Context, dag *DAGService, c cid.Cid) (bool, error) {
	if bad, err := rots(ctx, dag, c); err != nil || !bad {
		return false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if bad, err := rots(ctx, dag, c); err != nil || !bad {
		return false, err
	}
	return true, dag.bstore.DeleteBlock(ctx, c)
}

// rots reports whether the block held under c here does not hash to c; one not here
// does not.
func rots(ctx context.Context, dag *DAGService, c cid.Cid) (bool, error) {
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
	return !sum.Equals(c), nil
}
