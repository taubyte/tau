package keyring

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	taupeer "github.com/taubyte/tau/p2p/peer"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client"
)

// soleRing waits for s, linked to no other node, to hold a ring over itself alone
// and a share of it, and returns it. Nothing else can make that ring, so once
// there it stays until the node meets another.
func soleRing(t *testing.T, s *server) *keyringv1.StoredRing {
	t.Helper()
	var sole *keyringv1.StoredRing
	require.Eventually(t, func() bool {
		all, err := rings(s.storage)
		if err != nil || len(all) == 0 || !slices.Equal(all[0].GetPeers(), []string{s.self()}) {
			return false
		}
		if _, err := s.local.Get(t.Context(), all[0].GetId()); err != nil {
			return false
		}
		sole = all[0]
		return true
	}, 30*time.Second, 20*time.Millisecond, "a node apart never made a ring of its own")
	return sole
}

// keyOn is the stored copy req names as s answers it, asked again while it
// answers Unavailable.
func keyOn(t *testing.T, s *server, req *keyringv1.KeyRequest) (*keyringv1.StoredKey, error) {
	t.Helper()
	var got *keyringv1.StoredKey
	var err error
	require.Eventually(t, func() bool {
		var res *connect.Response[keyringv1.StoredKey]
		res, err = (&keyringHandler{s}).Key(t.Context(), connect.NewRequest(req))
		if err == nil {
			got = res.Msg
		}
		return connect.CodeOf(err) != connect.CodeUnavailable
	}, 30*time.Second, 20*time.Millisecond, "every read was Unavailable")
	return got, err
}

// holds is whether s keeps k itself, as it was acknowledged, found by all that
// names it: its key, version and copy. No other node is asked.
func holds(s *server, k *keyringv1.StoredKey) bool {
	held, err := version(s.storage, k.GetRef(), k.GetVersion(), k.GetCopy())
	return err == nil && proto.Equal(held, k)
}

// shelves is one service's store as a split leaves it: a shelf for each side
// while the sides are apart, and one for all of them once merged, as the
// service's own storage merges when its nodes meet.
type shelves struct {
	mu     sync.Mutex
	kept   []map[string][]byte
	listed []int
	merged bool
}

func newShelves(sides int) *shelves {
	s := &shelves{kept: make([]map[string][]byte, sides), listed: make([]int, sides)}
	for i := range s.kept {
		s.kept[i] = map[string][]byte{}
	}
	return s
}

// merge puts every side's secrets on one shelf. The sides name their secrets
// apart, so nothing is written over.
func (s *shelves) merge() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, other := range s.kept[1:] {
		maps.Copy(s.kept[0], other)
	}
	s.merged = true
}

// shelf is the store as one side reaches it.
type shelf struct {
	all  *shelves
	side int
}

var _ client.Store = shelf{}

func (s shelf) kept() map[string][]byte {
	if s.all.merged {
		return s.all.kept[0]
	}
	return s.all.kept[s.side]
}

func (s shelf) Get(_ context.Context, name string) ([]byte, error) {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	v, ok := s.kept()[name]
	if !ok {
		return nil, client.ErrNotFound
	}
	return bytes.Clone(v), nil
}

func (s shelf) Put(_ context.Context, name string, sealed []byte) error {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	s.kept()[name] = bytes.Clone(sealed)
	return nil
}

func (s shelf) Replace(_ context.Context, name string, old, sealed []byte) error {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	if !bytes.Equal(s.kept()[name], old) {
		return client.ErrChanged
	}
	s.kept()[name] = bytes.Clone(sealed)
	return nil
}

func (s shelf) Delete(_ context.Context, name string) error {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	delete(s.kept(), name)
	return nil
}

// listed is how many times the side listed its shelf. A rotation pass lists
// what it moves before moving any of it.
func (s shelf) listed() int {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	return s.all.listed[s.side]
}

func (s shelf) List(_ context.Context, prefix string) ([]string, error) {
	s.all.mu.Lock()
	defer s.all.mu.Unlock()
	s.all.listed[s.side]++
	var out []string
	for name := range s.kept() {
		if strings.HasPrefix(name, prefix) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out, nil
}

// splitSide is one side of a split: its keyring node, the ring it made alone,
// a service's secrets through a client on its node, and what that service set
// and was acknowledged.
type splitSide struct {
	srv     *server
	ring    *keyringv1.StoredRing
	secrets *client.Secrets
	acked   *keyringv1.StoredKey
}

// serve is owner's secrets in store through a client on node, holding nothing yet.
func serve(t *testing.T, node taupeer.Node, store client.Store, owner string, opts ...client.SecretsOption) *client.Secrets {
	t.Helper()
	s, err := client.New(node).Secrets(store, owner, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	return s
}

// sealedUnder is the key, version and ring a secret is sealed under.
func sealedUnder(ctx context.Context, store client.Store, name string) (*keyringv1.Sealed, error) {
	raw, err := store.Get(ctx, name)
	if err != nil {
		return nil, err
	}
	sealed := new(keyringv1.Sealed)
	return sealed, sealed.UnmarshalVT(raw)
}

// passes is what the last rotation passes answered, read after a wait that may
// still be running one.
type passes struct {
	mu   sync.Mutex
	last []error
}

func (p *passes) record(errs []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.last = errs
}

func (p *passes) String() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprint(p.last)
}

// Two keyring nodes that start apart each form a group of their own and make a
// ring, and a service on each seals secrets under its key, which each side's
// keyring stores at version 1 in its own ring. Once the nodes meet, raft merges
// the groups into one and the leader makes a ring over both. Whatever the merge
// keeps, nothing either side acknowledged may be lost: each stored key stays as it
// was acknowledged on every node, its ring stays until nothing uses it, the
// service rotates every secret onto the new ring, and then every secret either
// side set opens on every node with nothing held in memory, while the rings made
// apart retire.
func TestAKeyStoredOnEachSideOfASplitSurvivesTheHeal(t *testing.T) {
	clock := newFakeClock()
	c := newCluster(t, 0, withClock(clock))
	const owner, key = "auth", "sealing"
	r := &keyringv1.KeyRef{Owner: owner, Name: []string{key}}
	store := newShelves(2)
	set := map[string][]byte{}
	opts := []client.SecretsOption{client.WithRotationEvery(time.Hour), client.WithGrace(0)}

	sides := make([]*splitSide, 2)
	for i := range sides {
		sides[i] = &splitSide{srv: c.apart()}
	}
	for i, side := range sides {
		side.ring = soleRing(t, side.srv)
		members, err := side.srv.storage.(raftStorage).cluster.Members()
		require.NoError(t, err)
		require.Len(t, members, 1, "side %d is not a group of its own", i)
		side.secrets = serve(t, c.nodes[i], shelf{store, i}, owner, opts...)
		// The pass a client runs at once has found the shelf empty, so has nothing
		// to move; the next is an hour off.
		require.Eventually(t, func() bool { return shelf{store, i}.listed() > 0 }, 10*time.Second, 10*time.Millisecond)
		for n := range 3 {
			name, value := fmt.Sprintf("side-%d/before-%d", i, n), fmt.Appendf(nil, "side %d's secret %d", i, n)
			require.NoError(t, side.secrets.Set(t.Context(), key, name, value))
			set[name] = value
		}
		side.acked, err = keyOn(t, side.srv, &keyringv1.KeyRequest{Ref: r})
		require.NoError(t, err)
		require.EqualValues(t, 1, side.acked.GetVersion())
		require.Equal(t, side.ring.GetId(), side.acked.GetRing())
		sealed, err := sealedUnder(t.Context(), shelf{store, i}, fmt.Sprintf("side-%d/before-0", i))
		require.NoError(t, err)
		require.Equal(t, side.acked.GetCopy(), sealed.GetCopy(), "side %d sealed under a copy its keyring does not name newest", i)
	}
	require.NotEqual(t, sides[0].ring.GetId(), sides[1].ring.GetId())
	require.NotEqual(t, sides[0].acked.GetCopy(), sides[1].acked.GetCopy())

	c.heal()
	merged := c.awaitRing()
	store.merge()
	t.Logf("one group; ring %s at epoch %d over %d peers", merged.GetId(), merged.GetEpoch(), len(merged.GetPeers()))

	// The ring over both is on every node, made after the merge: every node has
	// applied the merge, so what it holds of the sides' keys is what the merge kept.
	// Every node orders the copies the same way, so names the same one newest.
	var newest *keyringv1.StoredKey
	for j, s := range c.srvs {
		k, err := version(s.storage, r, 0, "")
		require.NoError(t, err)
		if newest == nil {
			newest = k
		}
		assert.True(t, proto.Equal(newest, k), "node %d names another copy newest", j)
		for i, side := range sides {
			assert.True(t, holds(s, side.acked), "node %d no longer holds the key side %d's keyring acknowledged, encrypted to ring %s", j, i, side.ring.GetId())
			gone, err := retired(s.storage, side.ring.GetId())
			require.NoError(t, err)
			assert.False(t, gone, "node %d: side %d's ring %s retired while a key side %d acknowledged is encrypted to it", j, i, side.ring.GetId(), i)
		}
	}

	// Each side seals more after the heal, under the copy every node names newest.
	for i, side := range sides {
		for n := range 2 {
			name, value := fmt.Sprintf("side-%d/after-%d", i, n), fmt.Appendf(nil, "side %d's later secret %d", i, n)
			require.NoError(t, side.secrets.Set(t.Context(), key, name, value))
			set[name] = value
		}
	}

	// A rotation comes an hour on, long after the keys in use went cold and past the
	// keyring's minimum interval: each side's service starts again holding nothing.
	// A pass runs on each side until every secret is sealed under one version of
	// the key, in the ring over both. No newer ring comes, so no rotation is due
	// once there.
	clock.advance(time.Hour)
	for i, side := range sides {
		require.NoError(t, side.secrets.Close())
		side.secrets = serve(t, c.nodes[i], shelf{store, i}, owner, opts...)
	}
	names := slices.Sorted(maps.Keys(set))
	var rotated passes
	moved := assert.Eventually(t, func() bool {
		var errs []error
		for _, side := range sides {
			if err := side.secrets.Rotate(t.Context()); err != nil {
				errs = append(errs, err)
			}
		}
		rotated.record(errs)
		newest, err := version(sides[0].srv.storage, r, 0, "")
		if err != nil || newest.GetRing() != merged.GetId() {
			return false
		}
		for _, name := range names {
			sealed, err := sealedUnder(t.Context(), shelf{store, 0}, name)
			if err != nil || sealed.GetVersion() != newest.GetVersion() || sealed.GetCopy() != newest.GetCopy() || sealed.GetRing() != merged.GetId() {
				return false
			}
		}
		return true
	}, 60*time.Second, 50*time.Millisecond, "the secrets never all moved to one version in ring %s", merged.GetId())
	if !moved {
		t.Logf("the last rotation passes answered: %s", &rotated)
	}

	// Nothing is sealed under the rings made apart once every secret moved, and the
	// old version went with the grace of none: both retire, and every node drops
	// its share of them.
	if moved {
		assert.Eventually(t, func() bool {
			for _, s := range c.srvs {
				for _, side := range sides {
					gone, err := retired(s.storage, side.ring.GetId())
					if err != nil || !gone {
						return false
					}
					if _, err := s.local.Get(t.Context(), side.ring.GetId()); err == nil {
						return false
					}
				}
			}
			return true
		}, 60*time.Second, 50*time.Millisecond, "the rings made apart never retired once nothing used them")
	}

	// With nothing in memory, every secret either side set opens on every node.
	for j := range c.srvs {
		cold := serve(t, c.nodes[j], shelf{store, 0}, owner, client.WithRotationEvery(time.Hour))
		for _, name := range names {
			sealed, err := sealedUnder(t.Context(), shelf{store, 0}, name)
			require.NoError(t, err)
			got, err := cold.Get(t.Context(), name)
			if assert.NoError(t, err, "node %d: %s, sealed under version %d in ring %s, does not open", j, name, sealed.GetVersion(), sealed.GetRing()) {
				assert.Equal(t, set[name], got, "node %d: %s opens to another value", j, name)
			}
		}
	}
}
