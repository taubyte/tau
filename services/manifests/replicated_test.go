package manifests

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	logging "github.com/ipfs/go-log/v2"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/services/manifests/client"
)

// lww is a cluster of stores that replicate as kvdb does: every node writes locally,
// and merging keeps, per key, the write with the higher stamp. The stamps are the
// order the writes were made in, so which node's write survives a key both wrote is
// up to the test.
type lww struct {
	mu    sync.Mutex
	stamp uint64
	nodes []*lwwNode
}

type lwwWrite struct {
	value []byte
	stamp uint64
}

type lwwNode struct {
	*MemStore
	c    *lww
	rows map[string]lwwWrite
}

func newLWW(n int) *lww {
	c := &lww{}
	for range n {
		c.nodes = append(c.nodes, &lwwNode{MemStore: NewMemStore(), c: c, rows: map[string]lwwWrite{}})
	}
	return c
}

func (n *lwwNode) Put(ctx context.Context, key string, value []byte) error {
	n.c.mu.Lock()
	n.c.stamp++
	n.rows[key] = lwwWrite{value: append([]byte(nil), value...), stamp: n.c.stamp}
	n.c.mu.Unlock()
	return n.MemStore.Put(ctx, key, value)
}

// merge delivers every node's writes to every other.
func (c *lww) merge(t *testing.T) {
	t.Helper()
	for from := range c.nodes {
		for to := range c.nodes {
			c.deliver(t, from, to, "")
		}
	}
}

// deliver hands one node the writes another holds under any of these prefixes, as
// replication does when it brings some rows before others.
func (c *lww) deliver(t *testing.T, from, to int, prefixes ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	dst := c.nodes[to]
	for key, w := range c.nodes[from].rows {
		if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		if had, ok := dst.rows[key]; ok && had.stamp >= w.stamp {
			continue
		}
		dst.rows[key] = w
		require.NoError(t, dst.MemStore.Put(ctx, key, w.value))
	}
}

func stateOn(t *testing.T, s Store, at int64) (*State, *clockAt) {
	t.Helper()
	clock := &clockAt{at: time.Unix(at, 0)}
	r, err := NewState(WithStore(s), WithClock(clock))
	require.NoError(t, err)
	return r, clock
}

func ownerOf(t *testing.T, r *State, fqdn string) string {
	t.Helper()
	project, _, err := r.ResolveHost(ctx, fqdn)
	require.NoError(t, err)
	return project
}

// raceAnswers is what one node says of the deployments the race below touched.
type raceAnswers struct {
	owner, ownerEnv string
	app, tie        client.Pointer
}

func answersOf(r *State) (raceAnswers, error) {
	var a raceAnswers
	var err error
	if a.owner, a.ownerEnv, err = r.ResolveHost(ctx, "shop.example.com"); err != nil {
		return a, err
	}
	if a.app, err = r.Resolve(ctx, "app", "prod"); err != nil {
		return a, err
	}
	a.tie, err = r.Resolve(ctx, "tie", "prod")
	return a, err
}

// raceOn is two manifests nodes that cannot see each other publishing at once: both
// claim one name, both move one environment, and both publish one revision of
// another with different objects. Every check either makes passes, as it does when
// two nodes race.
func raceOn(t *testing.T, a, b *State) {
	t.Helper()
	_, err := a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	_, err = b.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"Shop.Example.com."}})
	require.NoError(t, err)

	_, err = a.Publish(ctx, client.Publication{Project: "app", Environment: "prod", Revision: 6, Compiled: []byte("app 6")})
	require.NoError(t, err)
	_, err = b.Publish(ctx, client.Publication{Project: "app", Environment: "prod", Revision: 5, Compiled: []byte("app 5")})
	require.NoError(t, err)

	_, err = a.Publish(ctx, client.Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie a")})
	require.NoError(t, err)
	_, err = b.Publish(ctx, client.Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie b")})
	require.NoError(t, err)
}

var raceWinner = raceAnswers{
	owner: "shop", ownerEnv: "prod",
	app: client.Pointer{Object: client.IDOf([]byte("app 6")), Revision: 6},
	tie: client.Pointer{Object: min(client.IDOf([]byte("tie a")), client.IDOf([]byte("tie b"))), Revision: 3},
}

// TWO NODES PUBLISHING AT ONCE AGREE. The name goes to the earlier claim, the
// environment to the higher revision, a tie to the lower object, on every node and
// whichever node published first. Every key either node writes here is its own, so
// what the store keeps of a key both wrote never comes into it: that is the next tests.
func TestNodesPublishingAtOnceResolveTheSameAnswers(t *testing.T) {
	for name, aFirst := range map[string]bool{"a writes first": true, "b writes first": false} {
		t.Run(name, func(t *testing.T) {
			c := newLWW(2)
			a, err := NewState(WithStore(c.nodes[0]), WithClock(&clockAt{at: time.Unix(100, 0)}))
			require.NoError(t, err)
			b, err := NewState(WithStore(c.nodes[1]), WithClock(&clockAt{at: time.Unix(200, 0)}))
			require.NoError(t, err)

			if aFirst {
				raceOn(t, a, b)
			} else {
				raceOnReversed(t, a, b)
			}
			c.merge(t)

			for _, r := range []*State{a, b} {
				got, err := answersOf(r)
				require.NoError(t, err)
				require.Equal(t, raceWinner, got)
			}

			_, err = b.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 2, Compiled: []byte("blog 2"), Hosts: []string{"shop.example.com"}})
			require.ErrorIs(t, err, client.ErrHostClaimed, "the claimant that lost hears it once it can see the winner")
		})
	}
}

// raceOnReversed is raceOn with b's writes made first.
func raceOnReversed(t *testing.T, a, b *State) {
	t.Helper()
	_, err := b.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"Shop.Example.com."}})
	require.NoError(t, err)
	_, err = a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)

	_, err = b.Publish(ctx, client.Publication{Project: "app", Environment: "prod", Revision: 5, Compiled: []byte("app 5")})
	require.NoError(t, err)
	_, err = a.Publish(ctx, client.Publication{Project: "app", Environment: "prod", Revision: 6, Compiled: []byte("app 6")})
	require.NoError(t, err)

	_, err = b.Publish(ctx, client.Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie b")})
	require.NoError(t, err)
	_, err = a.Publish(ctx, client.Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie a")})
	require.NoError(t, err)
}

// The same race over kvdb itself: two nodes, each with its own replica, publish while
// unlinked, and once linked both converge on the same answers.
func TestNodesPublishingAtOnceOverKVDBResolveTheSameAnswers(t *testing.T) {
	mn := peertest.Net(t)
	var (
		states []*State
		peers  []peer.Node
	)
	for _, at := range []int64{100, 200} {
		p := mn.Mock(t.Context())
		t.Cleanup(p.Close)
		db, err := pkgkvdb.Open(p, "manifests-race",
			pkgkvdb.WithLogger(logging.Logger("manifests-race")), pkgkvdb.WithRebroadcast(200*time.Millisecond))
		require.NoError(t, err)
		t.Cleanup(db.Close)
		store, err := NewKVStore(db)
		require.NoError(t, err)
		r, err := NewState(WithStore(store), WithClock(&clockAt{at: time.Unix(at, 0)}))
		require.NoError(t, err)
		states = append(states, r)
		peers = append(peers, p)
	}
	raceOn(t, states[0], states[1])

	require.NoError(t, mn.LinkAll())
	require.NoError(t, peers[1].Host().Connect(t.Context(), libp2ppeer.AddrInfo{ID: peers[0].ID(), Addrs: peers[0].Host().Addrs()}))

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, r := range states {
			got, err := answersOf(r)
			if assert.NoError(c, err) {
				assert.Equal(c, raceWinner, got)
			}
		}
	}, 60*time.Second, 250*time.Millisecond)
}

// A PUBLISH RETRIED ON A SECOND NODE KEEPS ITS FIRST CLAIM. shop claims at 10 on one
// node and, its client giving up, again at 30 on another that has not seen the first;
// blog claims at 20 on a third. Both of shop's publishes write the same pointer, and
// whichever of them the store keeps, shop claimed first.
func TestARetriedPublishKeepsItsFirstClaim(t *testing.T) {
	shop := client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}}
	blog := client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"shop.example.com"}}
	for name, retryLast := range map[string]bool{"the retry written last": true, "the retry written first": false} {
		t.Run(name, func(t *testing.T) {
			c := newLWW(3)
			first, _ := stateOn(t, c.nodes[0], 10)
			retry, _ := stateOn(t, c.nodes[1], 30)
			other, _ := stateOn(t, c.nodes[2], 20)
			order := []*State{first, other, retry}
			if !retryLast {
				order = []*State{retry, other, first}
			}
			for _, r := range order {
				p := shop
				if r == other {
					p = blog
				}
				_, err := r.Publish(ctx, p)
				require.NoError(t, err)
			}
			pointer := pointerKey("shop", "prod", 1, client.IDOf([]byte("shop")))
			require.Contains(t, c.nodes[0].rows, pointer)
			require.Contains(t, c.nodes[1].rows, pointer, "both nodes wrote the one pointer")
			c.merge(t)

			for _, r := range []*State{first, retry, other} {
				require.Equal(t, "shop", ownerOf(t, r, "shop.example.com"))
			}
		})
	}
}

// A POINTER SEEN BEFORE ITS CLAIMS NEITHER FREES THE NAME NOR MOVES ITS CLAIM. shop
// owns a name from 100, blog's claim at 150 behind it. shop rolls back by publishing
// its first object again as revision 3 on node b; node c, holding that object
// already, gets the pointer before the claim row. c still names shop, and shop
// publishing again through c does not reset when it claimed the name.
func TestAPointerSeenBeforeItsClaimsKeepsTheOwner(t *testing.T) {
	c := newLWW(3)
	a, clockA := stateOn(t, c.nodes[0], 100)
	b, clockB := stateOn(t, c.nodes[1], 150)
	r, clockC := stateOn(t, c.nodes[2], 0)

	first := client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop 1"), Hosts: []string{"shop.example.com"}}
	_, err := a.Publish(ctx, first)
	require.NoError(t, err)
	_, err = b.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	c.merge(t)

	clockA.at = time.Unix(200, 0)
	_, err = a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("shop 2"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	c.merge(t)

	clockB.at = time.Unix(300, 0)
	rollback := first
	rollback.Revision = 3
	_, err = b.Publish(ctx, rollback)
	require.NoError(t, err)
	c.deliver(t, 1, 2, pointerPrefix, objectPrefix)

	p, err := r.Resolve(ctx, "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, uint64(3), p.Revision, "c runs the rollback")
	require.Equal(t, "shop", ownerOf(t, r, "shop.example.com"), "and still names its owner")

	clockC.at = time.Unix(400, 0)
	_, err = r.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 4, Compiled: []byte("shop 4"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	c.merge(t)
	for _, n := range []*State{a, b, r} {
		require.Equal(t, "shop", ownerOf(t, n, "shop.example.com"))
	}
}

// A NAME CLAIMED AGAIN, ITS NEW CLAIM ROW NOT YET ARRIVED, IS NOT ANSWERED. shop
// claims a name at 100, drops it at 120 and claims it again at 300; blog claimed it
// at 150, while it was free. A node holding shop's pointers and only its first claim
// cannot date the second claim, so it answers for nobody rather than for shop on its
// first claim's time; once every row is in, blog owns the name.
func TestANameClaimedAgainWithNoRowYetIsNotAnswered(t *testing.T) {
	c := newLWW(2)
	a, clockA := stateOn(t, c.nodes[0], 100)
	b, _ := stateOn(t, c.nodes[1], 150)

	_, err := a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop 1"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	clockA.at = time.Unix(120, 0)
	_, err = a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 2, Compiled: []byte("shop 2"), Hosts: []string{"other.example.com"}})
	require.NoError(t, err)
	clockA.at = time.Unix(300, 0)
	_, err = a.Publish(ctx, client.Publication{Project: "shop", Environment: "prod", Revision: 3, Compiled: []byte("shop 3"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	_, err = b.Publish(ctx, client.Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)

	c.deliver(t, 0, 1, pointerPrefix, objectPrefix, claimsOn("shop.example.com")+"shop/prod/"+revisionSegment(1))
	_, _, err = b.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, errClaimInTransit)

	c.merge(t)
	for _, r := range []*State{a, b} {
		require.Equal(t, "blog", ownerOf(t, r, "shop.example.com"))
	}
}
