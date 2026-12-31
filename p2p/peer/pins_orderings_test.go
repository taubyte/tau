package peer

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ipfs/boxo/blockservice"
	"github.com/ipfs/boxo/blockstore"
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	ipld "github.com/ipfs/go-ipld-format"
)

// A race between the node's collector and the owners keeping its blocks, run in every
// order. The collector's timer does one thing when it fires, a collection, so its
// point is a collection. Each owner's point is one call: a write of one block, a pin,
// an unpin, a hold or its release. A hold, a pin and a collection each take the
// pinning lock, and a write holds its block before storing it, so no point of one
// actor lands inside another's, and the orders of the points are every interleaving
// there is. After each point the store is checked against the contract's model:
//
//   - a block a pin or a hold keeps is not deleted while it is kept: a tree keeps its
//     root and every block under it that is here, a block pin or hold only its block;
//   - a collection deletes every block nothing keeps, and only those;
//   - nothing else deletes a block.

// race is one order's state: the real store, and the model of it.
type race struct {
	t     *testing.T
	ctx   context.Context
	dag   *DAGService
	pins  *pinning
	nodes map[string]ipld.Node

	writes  map[string]*Writing
	held    map[string]*Held
	present map[string]bool
	keepers map[string]keeper
}

// keeper is what keeps a block in the model: a pin or a hold, of a tree or a block.
type keeper struct {
	root string
	kind Kind
}

func newRace(t *testing.T, nodes map[string]ipld.Node) *race {
	store := dssync.MutexWrap(datastore.NewMapDatastore())
	bs := blockstore.NewBlockstore(store)
	return &race{
		t:     t,
		ctx:   t.Context(),
		dag:   &DAGService{DAGService: merkledag.NewDAGService(blockservice.New(bs, nil)), bstore: bs, store: store},
		pins:  &pinning{store: store},
		nodes: nodes,

		writes:  map[string]*Writing{},
		held:    map[string]*Held{},
		present: map[string]bool{},
		keepers: map[string]keeper{},
	}
}

func (r *race) owner(name string) Pins { return Pins{p: r.pins, owner: name} }

func (r *race) writing(owner string) *Writing {
	if r.writes[owner] == nil {
		r.writes[owner] = r.owner(owner).Writing(r.dag)
	}
	return r.writes[owner]
}

// step is one point of one actor.
type step struct {
	label string
	take  func(r *race) error
}

// write stores block name through owner's write, which holds it until it ends.
func write(owner, name string) step {
	return step{"write " + name + " as " + owner, func(r *race) error {
		r.keepers["write "+owner+" "+name] = keeper{root: name, kind: Block}
		r.present[name] = true
		return r.writing(owner).Add(r.ctx, r.nodes[name])
	}}
}

// pinned pins root for owner's write, which ends it.
func pinned(owner, root string, kind Kind) step {
	return step{"pin " + root + " as " + owner, func(r *race) error {
		for k := range r.keepers {
			if strings.HasPrefix(k, "write "+owner+" ") {
				delete(r.keepers, k)
			}
		}
		r.keepers["pin "+owner+" "+root] = keeper{root: root, kind: kind}
		return r.writing(owner).Pin(r.ctx, "ref", r.nodes[root].Cid(), kind)
	}}
}

func unpinned(owner, root string) step {
	return step{"unpin " + root + " as " + owner, func(r *race) error {
		delete(r.keepers, "pin "+owner+" "+root)
		return r.owner(owner).Unpin(r.ctx, "ref", r.nodes[root].Cid())
	}}
}

// pinnedAlone pins root for owner with no write before it, as a pin awaited before
// its blocks arrive is.
func pinnedAlone(owner, root string, kind Kind) step {
	return step{"pin " + root + " as " + owner + " alone", func(r *race) error {
		r.keepers["pin "+owner+" "+root] = keeper{root: root, kind: kind}
		return r.owner(owner).Pin(r.ctx, "ref", r.nodes[root].Cid(), kind)
	}}
}

// asked is owner's write asking for name, here or not yet: a fetch's read, which
// holds the block before it asks.
func asked(owner, name string) step {
	return step{owner + " asks for " + name, func(r *race) error {
		r.keepers["write "+owner+" "+name] = keeper{root: name, kind: Block}
		r.writing(owner).hold(r.nodes[name].Cid())
		return nil
	}}
}

// fetching holds root as a tree, as a reader does while it streams a tree out.
func fetching(root string) step {
	return step{"hold " + root, func(r *race) error {
		r.keepers["hold "+root] = keeper{root: root, kind: Tree}
		r.held[root] = r.owner("fetch").Hold(r.nodes[root].Cid(), Tree)
		return nil
	}}
}

// arrived stores name as a fetch does, with no hold of its own.
func arrived(name string) step {
	return step{name + " arrives", func(r *race) error {
		r.present[name] = true
		return r.dag.Add(r.ctx, r.nodes[name])
	}}
}

func released(root string) step {
	return step{"release " + root, func(r *race) error {
		delete(r.keepers, "hold "+root)
		r.held[root].Release()
		return nil
	}}
}

func collection() step {
	return step{"collect", func(r *race) error {
		kept := r.kept()
		for name := range r.present {
			if !kept[name] {
				delete(r.present, name)
			}
		}
		_, err := r.pins.collect(r.ctx, r.dag)
		return err
	}}
}

// kept is every block the model's keepers keep.
func (r *race) kept() map[string]bool {
	kept := map[string]bool{}
	for _, k := range r.keepers {
		if k.kind == Block {
			kept[k.root] = true
			continue
		}
		stack := []string{k.root}
		for len(stack) > 0 {
			name := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if !r.present[name] || kept[name] {
				continue
			}
			kept[name] = true
			for _, l := range r.nodes[name].Links() {
				stack = append(stack, r.named(l.Cid))
			}
		}
	}
	return kept
}

func (r *race) named(c cid.Cid) string {
	for name, nd := range r.nodes {
		if nd.Cid().Equals(c) {
			return name
		}
	}
	r.t.Fatalf("no block is named %s", c)
	return ""
}

// here is every block the real store holds, by name.
func (r *race) here() map[string]bool {
	keys, err := r.dag.bstore.AllKeysChan(r.ctx)
	if err != nil {
		r.t.Fatal(err)
	}
	here := map[string]bool{}
	for c := range keys {
		for name, nd := range r.nodes {
			if string(nd.Cid().Hash()) == string(c.Hash()) {
				here[name] = true
			}
		}
	}
	return here
}

// interleavings is every order of the actors' steps that keeps each actor's own.
func interleavings(actors [][]step) [][]step {
	var out [][]step
	at := make([]int, len(actors))
	var next func(order []step)
	next = func(order []step) {
		done := true
		for i, a := range actors {
			if at[i] == len(a) {
				continue
			}
			done = false
			at[i]++
			next(append(slices.Clone(order), a[at[i]-1]))
			at[i]--
		}
		if done {
			out = append(out, order)
		}
	}
	next(nil)
	return out
}

// runOrders runs every order of the actors' steps on a store holding before, kept by
// nothing.
func runOrders(t *testing.T, nodes map[string]ipld.Node, before []string, actors ...[]step) {
	t.Helper()
	orders := interleavings(actors)
	for _, order := range orders {
		r := newRace(t, nodes)
		for _, name := range before {
			if err := arrived(name).take(r); err != nil {
				t.Fatal(err)
			}
		}
		for i, s := range order {
			if err := s.take(r); err != nil {
				t.Fatalf("%s: %v", s.label, err)
			}
			if here := r.here(); !maps.Equal(here, r.present) {
				t.Fatalf("after %s the store holds %v, the model %v", labels(order[:i+1]), slices.Sorted(maps.Keys(here)), slices.Sorted(maps.Keys(r.present)))
			}
		}
	}
	t.Logf("%d orders", len(orders))
}

func labels(order []step) string {
	var b strings.Builder
	for i, s := range order {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(s.label)
	}
	return b.String()
}

// tree is a root linking each leaf, with the leaves, by name.
func tree(root string, leaves ...string) map[string]ipld.Node {
	nodes := map[string]ipld.Node{}
	nd := merkledag.NodeWithData([]byte(root))
	for _, l := range leaves {
		leaf := merkledag.NewRawNode([]byte(l))
		nodes[l] = leaf
		if err := nd.AddNodeLink(l, leaf); err != nil {
			panic(err)
		}
	}
	nodes[root] = nd
	return nodes
}

// GAUNTLET, ORDERINGS: a write pinning a tree, a second owner keeping one of its
// blocks for itself, and the collector, in every order.
func TestGauntletAWriteAndAnotherOwnerRaceTheCollector(t *testing.T) {
	runOrders(t, tree("root", "leaf"), nil,
		[]step{write("w", "leaf"), write("w", "root"), pinned("w", "root", Tree), unpinned("w", "root")},
		[]step{pinnedAlone("o", "leaf", Block), unpinned("o", "leaf")},
		[]step{collection(), collection()},
	)
}

// GAUNTLET, ORDERINGS: a fetch asking for each block of a tree, one already here and
// kept by nothing, the others arriving, while another owner keeps that block for a
// while, and the collector, in every order.
func TestGauntletAFetchRacesTheCollector(t *testing.T) {
	runOrders(t, tree("root", "a", "b"), []string{"a"},
		[]step{asked("f", "root"), arrived("root"), asked("f", "a"), asked("f", "b"), arrived("b"), pinned("f", "root", Tree), unpinned("f", "root")},
		[]step{pinnedAlone("o", "a", Block), unpinned("o", "a")},
		[]step{collection(), collection()},
	)
}

// GAUNTLET, ORDERINGS: a reader holding a tree while it streams it out, its blocks
// arriving one by one, a write of one of them, and the collector, in every order.
func TestGauntletAHeldTreeRacesTheCollector(t *testing.T) {
	runOrders(t, tree("root", "a", "b"), nil,
		[]step{fetching("root"), arrived("root"), arrived("a"), arrived("b"), released("root")},
		[]step{write("w", "b"), pinned("w", "b", Block), unpinned("w", "b")},
		[]step{collection(), collection()},
	)
}

// The model is the contract's, so an order a collection breaks is caught: one that
// deleted a kept block fails the check after it.
func TestTheOrderingsCatchACollectionThatDeletesAKeptBlock(t *testing.T) {
	r := newRace(t, tree("root", "leaf"))
	for _, s := range []step{write("w", "leaf"), pinned("w", "leaf", Block)} {
		if err := s.take(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.dag.bstore.DeleteBlock(r.ctx, r.nodes["leaf"].Cid()); err != nil {
		t.Fatal(err)
	}
	if here := r.here(); maps.Equal(here, r.present) {
		t.Fatalf("the model missed a deleted block: %v", here)
	}
}
