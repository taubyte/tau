package secrets

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/pkg/secrets/tdh"
)

// leader keeps a key to any ring it has not retired, and records each ring asked.
type leader struct {
	retired map[string]bool
	asked   []string
}

// offering is one keyring node: it offers the rings it has applied and sends a
// store on to the leader.
type offering struct {
	keyringv1connect.KeyringServiceClient
	rings  []*keyringv1.Ring
	leader *leader
}

func (o offering) Rings(context.Context, *connect.Request[keyringv1.Empty]) (*connect.Response[keyringv1.RingList], error) {
	return connect.NewResponse(&keyringv1.RingList{Rings: o.rings}), nil
}

func (o offering) Store(_ context.Context, req *connect.Request[keyringv1.StoreRequest]) (*connect.Response[keyringv1.Stored], error) {
	ring := req.Msg.GetRing()
	o.leader.asked = append(o.leader.asked, ring)
	if o.leader.retired[ring] {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("ring "+ring+": keyring: not found"))
	}
	return connect.NewResponse(&keyringv1.Stored{Stored: true, Newest: &keyringv1.StoredKey{Ring: ring, Version: 1}}), nil
}

// reached is the keyring at the nodes given, in order.
type reached []keyringv1connect.KeyringServiceClient

func (r reached) Known() []peer.ID {
	out := make([]peer.ID, len(r))
	for i := range r {
		out[i] = peer.ID(strconv.Itoa(i))
	}
	return out
}

func (r reached) At(id peer.ID) (keyringv1connect.KeyringServiceClient, error) {
	i, err := strconv.Atoi(string(id))
	if err != nil {
		return nil, err
	}
	return r[i], nil
}

func (reached) Close() error { return nil }

// twoRings is an older ring over three live peers, which best prefers, and a newer
// one over two.
func twoRings(t *testing.T) (older, newer *keyringv1.Ring) {
	t.Helper()
	public, err := tdh.Group.Generator().MarshalBinary()
	require.NoError(t, err)
	older = &keyringv1.Ring{Id: "older", Public: public, Threshold: 2, Live: 3, Peers: []string{"a", "b", "c"}}
	newer = &keyringv1.Ring{Id: "newer", Public: public, Threshold: 2, Live: 2, Peers: []string{"a", "b", "c"}}
	require.Equal(t, older, best([]*keyringv1.Ring{newer, older}), "the ring best prefers is the one retired")
	return older, newer
}

var (
	someRef = &keyringv1.KeyRef{Owner: "vault", Name: []string{"p", "shop"}}
	dek     = bytes.Repeat([]byte{7}, 32)
)

func TestAKeyGoesToAnotherRingWhenTheOneOfferedWasRetired(t *testing.T) {
	older, newer := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true}}
	kr := newKeyringClient(reached{offering{rings: []*keyringv1.Ring{newer, older}, leader: l}})

	sk, key, err := kr.store(t.Context(), someRef, dek)
	require.NoError(t, err)
	require.Equal(t, "newer", sk.GetRing())
	require.Equal(t, dek, key)
	require.Equal(t, []string{"older", "newer"}, l.asked)
}

// A node that has not applied the newer ring offers only the retired one, so the
// next is looked for at every node.
func TestARingRetiredOnTheLeaderIsLookedPastAtEveryNode(t *testing.T) {
	older, newer := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true}}
	kr := newKeyringClient(reached{
		offering{rings: []*keyringv1.Ring{older}, leader: l},
		offering{rings: []*keyringv1.Ring{newer, older}, leader: l},
	})

	sk, _, err := kr.store(t.Context(), someRef, dek)
	require.NoError(t, err)
	require.Equal(t, "newer", sk.GetRing())
}

func TestAKeyEveryRingRefusesIsNotStored(t *testing.T) {
	older, newer := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true, "newer": true}}
	kr := newKeyringClient(reached{offering{rings: []*keyringv1.Ring{newer, older}, leader: l}})

	_, _, err := kr.store(t.Context(), someRef, dek)
	require.ErrorIs(t, err, ErrNoRing)
	require.Equal(t, []string{"older", "newer"}, l.asked, "each ring is asked once")
}
