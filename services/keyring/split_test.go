package keyring

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// acknowledged is a store the keyring answered with success: the key the caller
// made, the ring it encrypted it to, and what the keyring said it kept.
type acknowledged struct {
	side   int
	key    []byte
	ring   *keyringv1.StoredRing
	stored *keyringv1.StoredKey
}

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

// keyOn is version v of r as s answers it, asked again while it answers
// Unavailable.
func keyOn(t *testing.T, s *server, r *keyringv1.KeyRef, v uint64) (*keyringv1.StoredKey, error) {
	t.Helper()
	var got *keyringv1.StoredKey
	var err error
	require.Eventually(t, func() bool {
		var res *connect.Response[keyringv1.StoredKey]
		res, err = (&keyringHandler{s}).Key(t.Context(), connect.NewRequest(&keyringv1.KeyRequest{Ref: r, Version: v}))
		if err == nil {
			got = res.Msg
		}
		return connect.CodeOf(err) != connect.CodeUnavailable
	}, 30*time.Second, 20*time.Millisecond, "every read was Unavailable")
	return got, err
}

// Two keyring nodes that start apart each form a group of their own, each make a
// ring, and each take a store of one key: both answer success, version 1. Once
// they meet, raft merges the two groups into one. A store the keyring answered
// with success is one its caller seals secrets with, so whatever the merge keeps,
// each acknowledged version must still be there, as it was acknowledged, on every
// node, and still open to the key its caller made.
func TestAKeyStoredOnEachSideOfASplitSurvivesTheHeal(t *testing.T) {
	c := newCluster(t, 0)
	sides := []*server{c.apart(), c.apart()}
	r := ref("cm", "split")

	acks := make([]acknowledged, 0, len(sides))
	for i, s := range sides {
		ring := soleRing(t, s)
		members, err := s.storage.(raftStorage).cluster.Members()
		require.NoError(t, err)
		require.Len(t, members, 1, "side %d is not a group of its own", i)
		key := newKey(t)
		stored := storeKey(t, s, r, ring, key)
		require.True(t, stored.GetStored(), "side %d stored nothing", i)
		require.EqualValues(t, 1, stored.GetNewest().GetVersion())
		acks = append(acks, acknowledged{side: i, key: key, ring: ring, stored: stored.GetNewest()})
	}
	require.NotEqual(t, acks[0].ring.GetId(), acks[1].ring.GetId())
	require.False(t, bytes.Equal(acks[0].key, acks[1].key))

	c.heal()
	merged := c.awaitRing()
	t.Logf("one group; ring %s at epoch %d over %d peers", merged.GetId(), merged.GetEpoch(), len(merged.GetPeers()))

	held := make([]*keyringv1.StoredKey, len(sides))
	for i, s := range sides {
		k, err := keyOn(t, s, r, 1)
		require.NoError(t, err, "node %d holds no version 1 of the key", i)
		held[i] = k
		all, err := versions(s.storage, r)
		require.NoError(t, err)
		t.Logf("node %d holds %d version(s); version 1 is encrypted to ring %s", i, len(all), k.GetRing())
	}
	assert.True(t, proto.Equal(held[0], held[1]), "the nodes do not agree on version 1")

	for _, a := range acks {
		for i := range sides {
			assert.True(t, proto.Equal(a.stored, held[i]),
				"side %d's acknowledged version %d is not what node %d holds: encrypted to ring %s, node %d holds one encrypted to ring %s",
				a.side, a.stored.GetVersion(), i, a.ring.GetId(), i, held[i].GetRing())
		}
		assert.Eventually(t, func() bool {
			got, err := openKey(t.Context(), c, a.stored, a.ring)
			return err == nil && bytes.Equal(got, a.key)
		}, 10*time.Second, 20*time.Millisecond, "side %d's acknowledged key no longer opens to the key its caller stored", a.side)
	}

	// Every version kept is encrypted to a ring the keyring still holds.
	for i, s := range sides {
		all, err := versions(s.storage, r)
		require.NoError(t, err)
		for _, k := range all {
			_, err := ring(s.storage, k.GetRing())
			assert.NoError(t, err, "node %d: version %d is encrypted to a ring the keyring does not hold", i, k.GetVersion())
		}
		for _, a := range acks {
			gone, err := retired(s.storage, a.ring.GetId())
			require.NoError(t, err)
			_, noShare := s.local.Get(t.Context(), a.ring.GetId())
			t.Logf("node %d: side %d's ring retired=%v, share held=%v, version 1 is side %d's=%v",
				i, a.side, gone, noShare == nil, a.side, proto.Equal(held[i], a.stored))
		}
	}
}
