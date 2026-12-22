package instance

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
)

func TestADatabaseIsOpenedOncePerName(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	d := newDatabaseSet(mockPeer(t, mn), nil)
	t.Cleanup(func() { d.Close() })

	a, err := d.at("orders/a", nil)
	require.NoError(t, err)
	again, err := d.at("orders/a", nil)
	require.NoError(t, err)
	require.Same(t, a, again, "two opens of one name would be two replicas over one store")

	held, err := d.Holding(ctx, "orders/b")
	require.NoError(t, err)
	require.False(t, held, "a database never opened here holds nothing here")

	require.NoError(t, a.Put(ctx, "/k", []byte("v")))
	held, err = d.Holding(ctx, "orders/a")
	require.NoError(t, err)
	require.True(t, held)
	paths, err := d.Paths(ctx, "orders", 1)
	require.NoError(t, err)
	require.Equal(t, []string{"orders/a"}, paths)

	// A CLOSED ONE IS FORGOTTEN, so the next ask opens it again.
	a.Close()
	reopened, err := d.at("orders/a", nil)
	require.NoError(t, err)
	require.NotSame(t, a, reopened)
	v, err := reopened.Get(ctx, "/k")
	require.NoError(t, err)
	require.Equal(t, "v", string(v), "a restarted database reads what its peer holds")

	// CLOSING THE OLD ONE AGAIN LEAVES THE NEW ONE: it is no longer what the name
	// holds.
	a.Close()
	still, err := d.at("orders/a", nil)
	require.NoError(t, err)
	require.Same(t, reopened, still)
}

// askedT is a T a test's database reads, telling the test it was asked.
type askedT struct {
	asked chan struct{}
	once  sync.Once
}

func (a *askedT) Retention(context.Context) (time.Duration, error) {
	a.once.Do(func() { close(a.asked) })
	return 72 * time.Hour, nil
}

func TestASharedDatabaseFollowsTheTItsServiceHandsIt(t *testing.T) {
	mn := peertest.Net(t)
	d := newDatabaseSet(mockPeer(t, mn), nil)
	t.Cleanup(func() { d.Close() })
	region := &askedT{asked: make(chan struct{})}
	db, err := d.Database("follows", region)
	require.NoError(t, err)
	select {
	case <-region.asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the database never read its T")
	}
	again, err := d.Database("follows", nil)
	require.NoError(t, err)
	require.Same(t, db, again, "one database per name, whatever a later open hands it")
}

func TestAGroupIsTimedByTheNodesRaftKeys(t *testing.T) {
	mn := peertest.Net(t)
	root := t.TempDir()
	n := &Instance{Node: mockPeer(t, mn), cfg: Config{Root: root, Raft: quickRaft}}
	c, err := groups{n: n, peer: n.Node}.Group("built-in")
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	// LEADER WELL INSIDE raft's 30s default bootstrap.
	require.Eventually(t, c.IsLeader, 5*time.Second, 20*time.Millisecond)
}
