package manifests

import (
	"context"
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
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, from := range c.nodes {
		for _, to := range c.nodes {
			for key, w := range from.rows {
				if had, ok := to.rows[key]; ok && had.stamp >= w.stamp {
					continue
				}
				to.rows[key] = w
				require.NoError(t, to.MemStore.Put(ctx, key, w.value))
			}
		}
	}
}

// raceAnswers is what one node says of the deployments the race below touched.
type raceAnswers struct {
	owner, ownerEnv string
	app, tie        Pointer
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
	_, err := a.Publish(ctx, Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)
	_, err = b.Publish(ctx, Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"Shop.Example.com."}})
	require.NoError(t, err)

	_, err = a.Publish(ctx, Publication{Project: "app", Environment: "prod", Revision: 6, Compiled: []byte("app 6")})
	require.NoError(t, err)
	_, err = b.Publish(ctx, Publication{Project: "app", Environment: "prod", Revision: 5, Compiled: []byte("app 5")})
	require.NoError(t, err)

	_, err = a.Publish(ctx, Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie a")})
	require.NoError(t, err)
	_, err = b.Publish(ctx, Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie b")})
	require.NoError(t, err)
}

var raceWinner = raceAnswers{
	owner: "shop", ownerEnv: "prod",
	app: Pointer{Object: IDOf([]byte("app 6")), Revision: 6},
	tie: Pointer{Object: min(IDOf([]byte("tie a")), IDOf([]byte("tie b"))), Revision: 3},
}

// TWO NODES PUBLISHING AT ONCE AGREE, WHICHEVER WRITE THE STORE KEPT. The name goes
// to the earlier claim, the environment to the higher revision, a tie to the lower
// object, on every node and whichever node's writes were made last.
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

			_, err = b.Publish(ctx, Publication{Project: "blog", Environment: "prod", Revision: 2, Compiled: []byte("blog 2"), Hosts: []string{"shop.example.com"}})
			require.ErrorIs(t, err, ErrHostClaimed, "the claimant that lost hears it once it can see the winner")
		})
	}
}

// raceOnReversed is raceOn with b's writes made first.
func raceOnReversed(t *testing.T, a, b *State) {
	t.Helper()
	_, err := b.Publish(ctx, Publication{Project: "blog", Environment: "prod", Revision: 1, Compiled: []byte("blog"), Hosts: []string{"Shop.Example.com."}})
	require.NoError(t, err)
	_, err = a.Publish(ctx, Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("shop"), Hosts: []string{"shop.example.com"}})
	require.NoError(t, err)

	_, err = b.Publish(ctx, Publication{Project: "app", Environment: "prod", Revision: 5, Compiled: []byte("app 5")})
	require.NoError(t, err)
	_, err = a.Publish(ctx, Publication{Project: "app", Environment: "prod", Revision: 6, Compiled: []byte("app 6")})
	require.NoError(t, err)

	_, err = b.Publish(ctx, Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie b")})
	require.NoError(t, err)
	_, err = a.Publish(ctx, Publication{Project: "tie", Environment: "prod", Revision: 3, Compiled: []byte("tie a")})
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
