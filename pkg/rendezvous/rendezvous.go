// Package rendezvous answers "which peers own this resource" by computing it
// rather than agreeing on it.
//
// Rendezvous hashing (HRW): every peer is scored against the resource and the top
// `target` win, so every node with the same list of peers reaches the same answer
// with no leader or election. Storage, database and forge share it.
//
// Determinism: Score is a pure function of two strings and Desired sorts with a total
// tie-break, so nothing depends on map order or input order.
//
// Minimal reshuffle: when a peer leaves, only the resources it held move, each by
// one slot; when one joins, a resource either takes it or is untouched. Hashing mod
// the peer count would re-home nearly the whole keyspace on every change.
//
// Peer.Accepts is a decline and the only thing a peer says: a node can lie
// itself out of a placement set, never in. There is no capacity, weight or load to
// understate.
//
// A region weight would enter as a field on Peer and a change to score()
// (weighted rendezvous, -weight/ln(h/2^64)), with no change to Desired's shape.
//
// Callers name their own resource strings: storage places a shard's index and an
// object's bytes under unrelated strings, which lets a bucket outgrow one node.
package rendezvous

import (
	"cmp"
	"encoding/binary"
	"slices"

	"github.com/cespare/xxhash/v2"
)

// Peer is a node as rendezvous sees it: an identity, and one bit that can only ever
// remove it.
type Peer struct {
	// ID is the peer's identity — a libp2p peer id in every caller so far,
	// but this package only ever hashes and compares it, so it is a string.
	ID string

	// Accepts is false when the peer has declined placement: it is full, it
	// is degraded, or it is shutting down. A declining peer is skipped and
	// the next in ranking order takes the slot.
	Accepts bool
}

// Score is the rendezvous weight of one (resource, peer) pair. The strings are
// length-delimited rather than separated by a byte, so ("a\x00b", "c") and
// ("a", "b\x00c") score differently.
func Score(resource, peer string) uint64 {
	d := scoring(resource)
	d.WriteString(peer)
	return d.Sum64()
}

// scoring is the digest every peer's score starts from: the resource, written
// once and copied per peer.
func scoring(resource string) xxhash.Digest {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(resource)))
	var d xxhash.Digest
	d.Reset()
	d.Write(n[:])
	d.WriteString(resource)
	return d
}

// Rank returns every peer ordered by descending score, ties broken by
// ascending ID so the order is total. Declining peers are ranked like any
// other — Rank is the whole ordering, and Desired is what applies the decline.
//
// It copies rather than sorting the caller's slice: a ranking function that
// reorders its input makes every caller's second call depend on its first.
func Rank(resource string, peers []Peer) []Peer {
	base := scoring(resource)
	scored := make([]scoredPeer, len(peers))
	for i, m := range peers {
		d := base
		d.WriteString(m.ID)
		scored[i] = scoredPeer{Peer: m, score: d.Sum64()}
	}
	slices.SortFunc(scored, func(a, b scoredPeer) int {
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	ranked := make([]Peer, len(scored))
	for i, s := range scored {
		ranked[i] = s.Peer
	}
	return ranked
}

type scoredPeer struct {
	Peer
	score uint64
}

// Desired returns the ids of the top `target` accepting peers for a resource: the
// deterministic owner set. Fewer than `target` come back when the fleet is smaller
// or enough peers declined; whether that is an error is the caller's call.
//
// A duplicate ID in the input is returned once, so a view listing one peer twice
// does not become two replicas.
func Desired(resource string, peers []Peer, target int) []string {
	if target <= 0 {
		return nil
	}
	var held [8]scored
	top := best(held[:0], resource, peers, target)
	out := make([]string, len(top))
	for i, m := range top {
		out[i] = m.id
	}
	return out
}

type scored struct {
	id    string
	score uint64
}

// best is the top target accepting peers, distinct, in Rank's order, appended to
// dst: what Rank and then a filter give, without ranking the whole fleet.
func best(dst []scored, resource string, peers []Peer, target int) []scored {
	base := scoring(resource)
	for _, m := range peers {
		if !m.Accepts {
			continue
		}
		d := base
		d.WriteString(m.ID)
		c := scored{id: m.ID, score: d.Sum64()}

		at := len(dst)
		for at > 0 && ahead(c, dst[at-1]) {
			at--
		}
		if at == target || slices.ContainsFunc(dst, func(s scored) bool { return s.id == c.id }) {
			continue
		}
		if len(dst) < target {
			dst = append(dst, scored{})
		}
		copy(dst[at+1:], dst[at:len(dst)-1])
		dst[at] = c
	}
	return dst
}

// ahead is Rank's order: the higher score first, a tie by the lower id.
func ahead(a, b scored) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	return a.id < b.id
}

// Holds reports whether one peer is in the desired set: "is this mine?"
func Holds(resource string, peers []Peer, target int, id string) bool {
	if target <= 0 {
		return false
	}
	var held [8]scored
	for _, m := range best(held[:0], resource, peers, target) {
		if m.id == id {
			return true
		}
	}
	return false
}
