package keyring

import (
	"bytes"
	"encoding/base64"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

func newGenesis(t *testing.T) string {
	t.Helper()
	key, err := client.GenerateGenesis()
	require.NoError(t, err)
	return key
}

func TestANodeKeepsTheFirstGenesisKeyItTakes(t *testing.T) {
	srv := idle(t, broken{})
	ctx := t.Context()
	_, held := srv.genesisRing(ctx)
	require.False(t, held, "a node that took no genesis.yaml offers a genesis ring")

	require.ErrorIs(t, srv.keepGenesis(ctx, "not base64!"), ErrNotGenesis)
	require.ErrorIs(t, srv.keepGenesis(ctx, base64.StdEncoding.EncodeToString(make([]byte, 32))), ErrNotGenesis, "a zero key")
	require.ErrorIs(t, srv.keepGenesis(ctx, base64.StdEncoding.EncodeToString([]byte("short"))), ErrNotGenesis)

	require.NoError(t, srv.keepGenesis(ctx, newGenesis(t)))
	require.NoError(t, srv.loadGenesis(ctx))
	first, held := srv.genesisRing(ctx)
	require.True(t, held)
	assert.True(t, first.GetGenesis())
	assert.EqualValues(t, 1, first.GetThreshold())
	assert.Empty(t, first.GetPeers())

	require.NoError(t, srv.keepGenesis(ctx, newGenesis(t)))
	require.NoError(t, srv.loadGenesis(ctx))
	again, held := srv.genesisRing(ctx)
	require.True(t, held)
	assert.Equal(t, first.GetId(), again.GetId(), "a second genesis key replaced the one secrets are sealed under")
}

func TestOneNodesGenesisPartialOpensAKeyEncryptedToTheGenesisRing(t *testing.T) {
	srv := idle(t, broken{})
	ctx := t.Context()
	k := ref("signing")
	_, err := srv.genesisPartial(&keyringv1.GenesisRequest{Ref: k, Ring: "genesis-0", R: []byte{1}})
	require.ErrorIs(t, err, ErrNotFound, "a node holding no genesis ring answered for one")

	require.NoError(t, srv.keepGenesis(ctx, newGenesis(t)))
	require.NoError(t, srv.loadGenesis(ctx))
	ring, held := srv.genesisRing(ctx)
	require.True(t, held)
	public := tdh.Group.NewElement()
	require.NoError(t, public.UnmarshalBinary(ring.GetPublic()))
	key := bytes.Repeat([]byte{7}, 32)
	w, err := tdh.Wrap(public, key, aad(k, ring.GetId()))
	require.NoError(t, err)

	res, err := (&keyringHandler{srv}).GenesisPartial(ctx, connect.NewRequest(&keyringv1.GenesisRequest{Ref: k, Ring: ring.GetId(), R: w.R}))
	require.NoError(t, err)
	got, err := tdh.Unwrap(w, public, []*tdh.Partial{{ID: res.Msg.GetId(), D: res.Msg.GetD()}}, 1, aad(k, ring.GetId()))
	require.NoError(t, err)
	assert.Equal(t, key, got)

	_, err = (&keyringHandler{srv}).GenesisPartial(ctx, connect.NewRequest(&keyringv1.GenesisRequest{Ref: k, Ring: "genesis-other", R: w.R}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = srv.genesisPartial(&keyringv1.GenesisRequest{Ref: &keyringv1.KeyRef{}, Ring: ring.GetId(), R: w.R})
	require.ErrorIs(t, err, ErrInvalidRef)
	_, err = srv.genesisPartial(&keyringv1.GenesisRequest{Ref: k, Ring: ring.GetId()})
	require.ErrorIs(t, err, ErrInvalidRef)
	_, err = srv.genesisPartial(&keyringv1.GenesisRequest{Ref: k, Ring: ring.GetId(), R: []byte("not a point")})
	require.Error(t, err)
}

func TestStartKeepsTheGenesisKeyItsNodeFoundForEveryLaterBoot(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	ctx := t.Context()
	m := &machine{Node: p, root: t.TempDir(), Served: &service.Served{}}
	m.running = []service.Running{{Service: groupsOn{p}}, {Service: &genesis.File{Key: "garbage"}}}
	require.ErrorIs(t, refusal(t, m), ErrNotGenesis)

	m.running[1] = service.Running{Service: &genesis.File{Key: newGenesis(t)}}
	s, err := New(m)
	require.NoError(t, err)
	require.NoError(t, s.Start(ctx))
	ring, held := s.(*server).genesisRing(ctx)
	require.True(t, held)
	offered, err := s.(*server).offered(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, offered)
	assert.Equal(t, ring.GetId(), offered[len(offered)-1].GetId(), "the genesis ring is offered last")
	require.NoError(t, s.Close())

	// The next boot finds no genesis.yaml: the share it kept is what it offers.
	m.running = m.running[:1]
	again, err := New(m)
	require.NoError(t, err)
	require.NoError(t, again.Start(ctx))
	t.Cleanup(func() { again.Close() })
	kept, held := again.(*server).genesisRing(ctx)
	require.True(t, held)
	assert.Equal(t, ring.GetId(), kept.GetId())
}
