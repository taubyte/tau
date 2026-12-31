package keyring

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/ipfs/go-datastore"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

var errBroken = errors.New("storage is broken")

// broken is a Storage every read and write of fails.
type broken struct{}

func (broken) Get(string) ([]byte, bool, error) { return nil, false, errBroken }
func (broken) Keys(string) ([]string, error)    { return nil, errBroken }
func (broken) Write(...Write) error             { return errBroken }
func (broken) Sync() error                      { return errBroken }
func (broken) Leading() bool                    { return true }
func (broken) Leader() (peer.ID, error)         { return "", errBroken }
func (broken) Healthy() bool                    { return false }
func (broken) Close() error                     { return nil }

// garbled is a Storage that lists a copy below any prefix, of a version or of
// a key, and holds bytes no record decodes from.
type garbled struct{ broken }

func (garbled) Get(string) ([]byte, bool, error) { return []byte{0xff, 0xff}, true, nil }
func (garbled) Keys(prefix string) ([]string, error) {
	return []string{prefix + "00000000000000000001/" + garbledCopy, prefix + garbledCopy}, nil
}

const garbledCopy = "00000000000000000000000000000000"

// vanished is a Storage that lists one key and holds nothing under it: a ring
// retired between the listing and its read.
type vanished struct{ broken }

func (vanished) Get(string) ([]byte, bool, error) { return nil, false, nil }
func (vanished) Keys(prefix string) ([]string, error) {
	return []string{prefix + "gone"}, nil
}

func TestARingRetiredWhileItIsListedIsNoRing(t *testing.T) {
	all, err := rings(vanished{})
	require.NoError(t, err)
	assert.Empty(t, all)
	_, err = ring(vanished{}, "gone")
	assert.ErrorIs(t, err, ErrNotFound, "one ring asked for by name still says so")
}

func TestStartRefusesWhatItCannotStartWith(t *testing.T) {
	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	m := &machine{Node: p, Served: &service.Served{}}

	require.ErrorIs(t, refusal(t, m), ErrNoRoot)
	m.root = t.TempDir()
	require.ErrorIs(t, refusal(t, m), ErrNoConsensus)
	m.config = func(any) error { return errBroken }
	require.ErrorIs(t, refusal(t, m), errBroken)
	m.config = nil
	m.running = []service.Running{{Service: groupsOn{p}}}
	require.Error(t, refusal(t, m, WithMaxVersions(1)))

	m.config = func(into any) error {
		*into.(*Config) = Config{Key: "configured"}
		return nil
	}
	s, err := New(m)
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	t.Cleanup(func() { s.Close() })
	require.Error(t, s.(*server).serve(t.Context()), "a keyring starts once")
	require.NoError(t, s.Close())
	require.ErrorIs(t, s.(*server).serve(t.Context()), errClosed)
	require.NoError(t, (&server{}).Close(), "one never started closes as nothing")
}

func TestSharesAreSealedAtRest(t *testing.T) {
	key, err := GenerateAtRestKey()
	require.NoError(t, err)
	raw, err := base64.StdEncoding.DecodeString(key)
	require.NoError(t, err)
	require.Len(t, raw, AtRestKeySize)

	mn := peertest.Net(t)
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	configured, err := newAtRest(p.Host(), key)
	require.NoError(t, err)
	assert.Contains(t, configured.posture(), "configured")
	derived, err := newAtRest(p.Host(), "")
	require.NoError(t, err)
	assert.Contains(t, derived.posture(), "node-local")

	sealed, err := configured.seal([]byte("share"))
	require.NoError(t, err)
	opened, err := configured.open(sealed)
	require.NoError(t, err)
	assert.Equal(t, "share", string(opened))
	_, err = derived.open(sealed)
	require.Error(t, err, "another key opens nothing")
	_, err = configured.open([]byte("short"))
	require.Error(t, err)
}

func TestAShareThatCannotBeOpenedIsNoShare(t *testing.T) {
	c := newCluster(t, 1)
	ring := c.awaitRing()
	s := c.srvs[0]
	local := s.local.(*shares)
	ctx := t.Context()

	at, err := local.StoredAt(ctx, ring.GetId())
	require.NoError(t, err)
	assert.False(t, at.IsZero())
	_, err = local.StoredAt(ctx, "absent")
	require.Error(t, err)

	require.NoError(t, local.ds.Put(ctx, datastore.NewKey(sharePrefix+"garbage"), []byte("not sealed")))
	_, err = local.Get(ctx, "garbage")
	require.Error(t, err)
	sealed, err := local.atRest.seal([]byte{0xff, 0xff})
	require.NoError(t, err)
	require.NoError(t, local.ds.Put(ctx, datastore.NewKey(sharePrefix+"undecodable"), sealed))
	_, err = local.Get(ctx, "undecodable")
	require.Error(t, err)
	require.NoError(t, local.Delete(ctx, "garbage"))
}

func TestAStorageThatFailsIsAnErrorEverywhere(t *testing.T) {
	r := ref("k")
	for _, s := range []Storage{broken{}, garbled{}} {
		_, err := versions(s, r)
		assert.Error(t, err)
		_, err = version(s, r, 0, "")
		assert.Error(t, err)
		_, err = version(s, r, 3, "")
		assert.Error(t, err)
		_, err = version(s, r, 3, garbledCopy)
		assert.Error(t, err)
		_, err = rings(s)
		assert.Error(t, err)
		_, err = ring(s, "x")
		assert.Error(t, err)
		_, err = ringsInUse(s)
		assert.Error(t, err)
		_, _, err = leaseAt(s, leasePrefix+"x")
		assert.Error(t, err)
	}
	_, err := retired(broken{}, "x")
	assert.Error(t, err)
	_, err = epoch(broken{})
	assert.Error(t, err)
	_, err = epoch(garbled{})
	assert.Error(t, err, "an epoch that is not a number")

	srv := idle(t, broken{})
	ctx := t.Context()
	_, err = srv.store(&keyringv1.StoreRequest{Ref: r, Ring: "x", R: []byte("r"), Encrypted: []byte("e")})
	assert.Error(t, err)
	assert.Error(t, srv.release(&keyringv1.KeyRequest{Ref: r, Version: 2, Copy: garbledCopy}))
	assert.Error(t, srv.sweep(nil))
	assert.Error(t, srv.unlease(&keyringv1.StoredKey{Ref: r, Version: 2, Copy: garbledCopy}, 1))
	_, err = srv.key(&keyringv1.KeyRequest{Ref: r})
	assert.Error(t, err)
	_, err = srv.offered(ctx)
	assert.Error(t, err)
	assert.Error(t, srv.retire())
	assert.Error(t, srv.repair(ctx))
	assert.Error(t, srv.dropRetired(ctx))
	assert.Error(t, srv.ringIfDue(ctx))
	assert.Error(t, srv.reconcile(ctx))
	_, err = srv.replay("x", "y")
	assert.Error(t, err)
}

func TestTheRoundTableStaysBounded(t *testing.T) {
	c := newCluster(t, 1)
	c.awaitRing()
	srv := c.srvs[0]
	peers := []string{srv.self(), "12D3KooWAbsentPeerAbsentPeerAbsentPeerAbsentMe"}
	for e := range uint64(maxRounds + 3) {
		_, err := srv.joinRound(t.Context(), roundID(1000+e, peers), 1000+e, peers)
		require.NoError(t, err)
	}
	srv.mu.Lock()
	n := len(srv.rounds)
	srv.mu.Unlock()
	assert.LessOrEqual(t, n, maxRounds)

	_, err := srv.joinRound(t.Context(), "not-its-id", 1, peers)
	require.ErrorContains(t, err, "does not name")
	_, err = srv.joinRound(t.Context(), roundID(1, []string{"someone"}), 1, []string{"someone"})
	require.ErrorContains(t, err, "not a peer")
}

func TestAwaitGivesUpWithItsCaller(t *testing.T) {
	c := newCluster(t, 1)
	c.awaitRing()
	srv := c.srvs[0]
	r := &round{id: "never", done: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, srv.await(ctx, r), context.Canceled)

	require.NoError(t, srv.Close())
	require.ErrorIs(t, srv.await(t.Context(), r), context.Canceled, "a closing keyring stops waiting")
	// Work asked for after Close never starts: Wait would hold for it otherwise.
	srv.background(func() { t.Error("ran after close") })
	srv.wg.Wait()
}

// refusal is why the keyring does not run on h: what New or Start refuses, or nil.
func refusal(t *testing.T, h service.Host, opts ...Option) error {
	t.Helper()
	s, err := New(h, opts...)
	if err != nil {
		return err
	}
	t.Cleanup(func() { s.Close() })
	return s.Start(t.Context())
}
