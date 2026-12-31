package client_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/keyring/client"
)

func TestASecretOpensWithTheKeyItWasSealedUnder(t *testing.T) {
	c := newCloud(t, 3)
	store := newMemory()
	s := c.secrets(store)
	ctx := t.Context()

	require.NoError(t, set(t, s, "p/shop/prod", "shop/prod/stripe", "sk_live_123"))
	got, err := get(t, s, "shop/prod/stripe")
	require.NoError(t, err)
	assert.Equal(t, "sk_live_123", string(got))

	// The store holds it sealed, naming its key, version and ring.
	raw, err := store.Get(ctx, "shop/prod/stripe")
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sk_live_123")
	sealed := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
	assert.Equal(t, "vault", sealed.GetKey().GetOwner())
	assert.Equal(t, []string{"p", "shop", "prod"}, sealed.GetKey().GetName())
	assert.EqualValues(t, 1, sealed.GetVersion())
	assert.NotEmpty(t, sealed.GetRing())

	// Moved under another name, it opens nowhere.
	require.NoError(t, store.Put(ctx, "shop/prod/elsewhere", raw))
	_, err = s.Get(ctx, "shop/prod/elsewhere")
	require.Error(t, err)

	// A second secret under the same key, and another under a key of its own.
	require.NoError(t, set(t, s, "p/shop/prod", "shop/prod/db", "user:pass"))
	require.NoError(t, set(t, s, "p/shop/dev", "shop/dev/db", "dev:pass"))
	names, err := s.List(ctx, "shop/prod/")
	require.NoError(t, err)
	assert.Equal(t, []string{"shop/prod/db", "shop/prod/elsewhere", "shop/prod/stripe"}, names)

	require.NoError(t, s.Delete(ctx, "shop/prod/stripe"))
	_, err = s.Get(ctx, "shop/prod/stripe")
	require.ErrorIs(t, err, client.ErrNotFound)

	// A fresh client with nothing hot opens them from the keyring.
	again := c.secrets(store)
	got, err = get(t, again, "shop/dev/db")
	require.NoError(t, err)
	assert.Equal(t, "dev:pass", string(got))
}

func TestTwoWritersMintingAKeyAtOnceShareOne(t *testing.T) {
	c := newCloud(t, 2)
	store := newMemory()
	a, b := c.secrets(store), c.secrets(store)
	ctx := t.Context()

	var wg sync.WaitGroup
	for i, s := range []*client.Secrets{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, set(t, s, "auth/signing", []string{"from-a", "from-b"}[i], "value"))
		}()
	}
	wg.Wait()

	// Each opens the other's: one key, the version the keyring kept.
	for _, s := range []*client.Secrets{a, b} {
		for _, name := range []string{"from-a", "from-b"} {
			got, err := get(t, s, name)
			require.NoError(t, err, name)
			assert.Equal(t, "value", string(got))
		}
	}
	for _, name := range []string{"from-a", "from-b"} {
		raw, err := store.Get(ctx, name)
		require.NoError(t, err)
		sealed := new(keyringv1.Sealed)
		require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
		assert.EqualValues(t, 1, sealed.GetVersion(), "two writers made two keys")
	}
}

func TestRotationMovesSecretsToANewerRingAndReleasesTheOldKey(t *testing.T) {
	c := newCloud(t, 2, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond),
		keyring.WithReleaseLease(300*time.Millisecond), keyring.WithKeyLifetime(time.Hour))
	store := newMemory()
	s := c.secrets(store)
	ctx := t.Context()

	require.NoError(t, set(t, s, "cm/certs", "leaf-1", "private key"))
	raw, err := store.Get(ctx, "leaf-1")
	require.NoError(t, err)
	before := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, before))

	// Once a newer ring is on offer, a pass moves the secret to it.
	var after *keyringv1.Sealed
	require.Eventually(t, func() bool {
		if err := s.Rotate(ctx); err != nil {
			return false
		}
		raw, err := store.Get(ctx, "leaf-1")
		if err != nil {
			return false
		}
		after = new(keyringv1.Sealed)
		return codec.DecodeNonEmpty(raw, after) == nil && after.GetVersion() > before.GetVersion() && after.GetRing() != before.GetRing()
	}, 60*time.Second, 200*time.Millisecond, "the secret was never moved to a newer ring")

	got, err := get(t, s, "leaf-1")
	require.NoError(t, err)
	assert.Equal(t, "private key", string(got))

	// The pass that moved the secret released the copy it left, and forgot it; the
	// keyring deletes it once its lease passes with no use. Reading it would be a
	// use, so the wait is on its ring, which retires once no copy is encrypted to it
	// and never comes back.
	ref := &keyringv1.KeyRef{Owner: "vault", Name: []string{"cm", "certs"}}
	assert.False(t, s.Hot(&keyringv1.StoredKey{Ref: ref, Version: before.GetVersion(), Copy: before.GetCopy()}), "the old key stayed in memory")
	assert.Zero(t, s.Unreleased())
	require.Eventually(t, func() bool {
		rings, err := c.nodes.Offered(ctx)
		return err == nil && !slices.ContainsFunc(rings, func(r *keyringv1.Ring) bool { return r.GetId() == before.GetRing() })
	}, 30*time.Second, 100*time.Millisecond, "the old key's ring never retired")
	_, err = s.Key(ctx, ref, before.GetVersion())
	assert.ErrorIs(t, err, client.ErrNoKey, "the old key is still kept")
}

// changing is a Store whose secrets change under every Replace: a value set by
// another node between a rotation's read and its write.
type changing struct{ *memory }

func (changing) Replace(context.Context, string, []byte, []byte) error { return client.ErrChanged }

func TestARotationNeverOverwritesAValueSetMeanwhile(t *testing.T) {
	c := newCloud(t, 1, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond))
	store := changing{newMemory()}
	s := c.secrets(store)
	ctx := t.Context()

	require.NoError(t, set(t, s, "k", "n", "v"))
	raw, err := store.Get(ctx, "n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		sk, err := s.Key(ctx, &keyringv1.KeyRef{Owner: "vault", Name: []string{"k"}}, 0)
		if err != nil {
			return false
		}
		err = s.Rotate(ctx)
		if rpctest.SendAgain(err) {
			return false
		}
		require.NoError(t, err)
		return sk.GetVersion() > 1
	}, 30*time.Second, 200*time.Millisecond)
	kept, err := store.Get(ctx, "n")
	require.NoError(t, err)
	assert.Equal(t, raw, kept, "a refused Replace was written anyway")

	// And the version that secret is still sealed under is kept in the keyring.
	_, err = rpctest.Again(t, func() (*keyringv1.StoredKey, error) {
		return s.Key(ctx, &keyringv1.KeyRef{Owner: "vault", Name: []string{"k"}}, 1)
	})
	require.NoError(t, err, "a key a secret is sealed under was deleted")
	assert.Zero(t, s.Unreleased(), "a copy a secret is still under was taken to be left")
}

// racing is a Store where another node seals "b" again, under the newest key,
// between a rotation's read and its first write.
type racing struct {
	*memory
	other    *client.Secrets
	value    []byte
	once     sync.Once
	otherErr error
}

func (r *racing) Replace(ctx context.Context, name string, old, sealed []byte) error {
	r.once.Do(func() { r.otherErr = r.other.Set(ctx, "k", "b", r.value) })
	return r.memory.Replace(ctx, name, old, sealed)
}

// A rotation that finds a secret moved by another node meanwhile counts it under
// what it is sealed under now: the copy every secret left is released, and goes
// once its lease passes with no use, its ring with it.
func TestARotationReleasesACopyAnotherNodeMovedASecretOff(t *testing.T) {
	c := newCloud(t, 2, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond),
		keyring.WithReleaseLease(300*time.Millisecond), keyring.WithKeyLifetime(time.Hour))
	ctx := t.Context()
	shared := newMemory()
	store := &racing{memory: shared, other: c.secrets(shared), value: []byte("vb")}
	s := c.secrets(store)
	require.NoError(t, s.Set(ctx, "k", "a", []byte("va")))
	require.NoError(t, s.Set(ctx, "k", "b", []byte("vb")))
	raw, err := store.Get(ctx, "a")
	require.NoError(t, err)
	before := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, before))

	require.Eventually(t, func() bool {
		if err := s.Rotate(ctx); err != nil {
			return false
		}
		for _, name := range []string{"a", "b"} {
			raw, err := store.Get(ctx, name)
			if err != nil {
				return false
			}
			now := new(keyringv1.Sealed)
			if codec.DecodeNonEmpty(raw, now) != nil || now.GetVersion() <= before.GetVersion() {
				return false
			}
		}
		return true
	}, 60*time.Second, 200*time.Millisecond, "the secrets never moved off version %d", before.GetVersion())
	require.NoError(t, store.otherErr)
	assert.Zero(t, s.Unreleased())
	for name, want := range map[string]string{"a": "va", "b": "vb"} {
		got, err := s.Get(ctx, name)
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}
	require.Eventually(t, func() bool {
		rings, err := c.nodes.Offered(ctx)
		return err == nil && !slices.ContainsFunc(rings, func(r *keyringv1.Ring) bool { return r.GetId() == before.GetRing() })
	}, 30*time.Second, 100*time.Millisecond, "the copy every secret left was never released")
}

// A key in use is rotated once less than a quarter of its lifetime is left, with
// no newer ring on offer, and the copy it left is released.
func TestAKeyNearItsExpiryIsRotated(t *testing.T) {
	c := newCloud(t, 1, keyring.WithMinInterval(0), keyring.WithKeyLifetime(time.Hour), keyring.WithReleaseLease(time.Minute))
	ctx := t.Context()
	clock := &fakeClock{at: time.Now()}
	store := newMemory()
	s := c.secrets(store, client.WithClock(clock))
	require.NoError(t, s.Set(ctx, "k", "n", []byte("v")))
	sealedVersion := func() uint64 {
		raw, err := store.Get(ctx, "n")
		require.NoError(t, err)
		sealed := new(keyringv1.Sealed)
		require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
		return sealed.GetVersion()
	}
	require.EqualValues(t, 1, sealedVersion())

	require.NoError(t, s.Rotate(ctx))
	require.EqualValues(t, 1, sealedVersion(), "a key with most of its lifetime left was rotated")
	clock.advance(46 * time.Minute)
	require.NoError(t, s.Rotate(ctx))
	assert.EqualValues(t, 2, sealedVersion(), "a key in its last quarter was not rotated")
	assert.Zero(t, s.Unreleased())
	got, err := s.Get(ctx, "n")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
}

func TestAHotKeyIsForgottenOnlyWhileTheKeyringIsHealthy(t *testing.T) {
	c := newCloud(t, 1)
	clock := newFakeClock()
	s := c.secrets(newMemory(), client.WithHotFor(time.Minute), client.WithHoldFor(time.Minute), client.WithClock(clock))
	ctx := t.Context()
	ref := &keyringv1.KeyRef{Owner: "vault", Name: []string{"k"}}

	require.NoError(t, set(t, s, "k", "a", "1"))
	held, err := rpctest.Again(t, func() (*keyringv1.StoredKey, error) { return s.Key(ctx, ref, 1) })
	require.NoError(t, err)
	clock.advance(30 * time.Second)
	s.ForgetIdle(ctx)
	require.True(t, s.Hot(held), "a key in use was forgotten")

	// Whether the keyring is healthy is its answer only when the network carried it: a
	// node that did not answer is taken as one that is not, and the key is held a
	// while longer, so the pass runs until one asked with nothing faulted.
	for {
		clock.advance(time.Minute)
		before := c.faults()
		s.ForgetIdle(ctx)
		if c.faults() == before {
			break
		}
	}
	require.False(t, s.Hot(held), "an idle key stayed while the keyring was healthy")

	// Hot again, then the keyring goes: the key is held, and its secrets still open.
	_, err = get(t, s, "a")
	require.NoError(t, err)
	for _, r := range c.rings {
		require.NoError(t, r.Close())
	}
	clock.advance(2 * time.Minute)
	s.ForgetIdle(ctx)
	got, err := s.Get(ctx, "a")
	require.NoError(t, err, "a key was dropped while the keyring was down")
	assert.Equal(t, "1", string(got))

	// Held, it waits out the hold before asking again.
	clock.advance(30 * time.Second)
	s.ForgetIdle(ctx)
	assert.True(t, s.Hot(held))
}

func TestWhatSecretsRefuses(t *testing.T) {
	none := alone(t)
	_, err := none.Secrets(newMemory(), "")
	require.ErrorIs(t, err, client.ErrInvalid)
	_, err = none.Secrets(newMemory(), "a/b")
	require.ErrorIs(t, err, client.ErrInvalid)
	for _, o := range []client.SecretsOption{client.WithHotFor(0), client.WithHoldFor(0), client.WithRotationEvery(0)} {
		_, err := none.Secrets(newMemory(), "o", o)
		require.Error(t, err)
	}

	store := newMemory()
	s, err := none.Secrets(store, "o")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	ctx := t.Context()
	require.ErrorIs(t, s.Set(ctx, "k", "", nil), client.ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "a//b", "n", nil), client.ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "..", "n", nil), client.ErrInvalid)
	_, err = s.Get(ctx, "")
	require.ErrorIs(t, err, client.ErrInvalid)
	require.ErrorIs(t, s.Delete(ctx, ""), client.ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "k", "n", []byte("v")), client.ErrUnreachable)
	_, err = s.Get(ctx, "absent")
	require.ErrorIs(t, err, client.ErrNotFound)

	require.NoError(t, store.Put(ctx, "garbled", []byte{0xff, 0xff}))
	_, err = s.Get(ctx, "garbled")
	require.Error(t, err)
	foreign, err := (&keyringv1.Sealed{Key: &keyringv1.KeyRef{Owner: "other", Name: []string{"k"}}, Version: 1}).MarshalVT()
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, "foreign", foreign))
	_, err = s.Get(ctx, "foreign")
	require.ErrorContains(t, err, "not this service's")
	require.Error(t, s.Rotate(ctx), "a store holding what cannot be read is reported")
}

func TestASecretWhoseRingLostItsThresholdFailsClosed(t *testing.T) {
	c := newCloud(t, 3)
	store := newMemory()
	require.NoError(t, set(t, c.secrets(store), "k", "n", "v"))

	// A client with nothing hot, after two of the ring's three peers are gone. It fails
	// closed whatever the network does: below the ring's threshold, or with a code to
	// send again. Which is the ring's alone only when the network carried the read
	// intact.
	fresh := c.secrets(store)
	require.NoError(t, c.rings[1].Close())
	require.NoError(t, c.rings[2].Close())
	for {
		before := c.faults()
		_, err := fresh.Get(t.Context(), "n")
		if c.faults() == before {
			require.ErrorContains(t, err, "partial decryptions", "a secret opened below its ring's threshold")
			return
		}
		require.Error(t, err, "a secret opened below its ring's threshold")
		require.True(t, strings.Contains(err.Error(), "partial decryptions") || rpctest.SendAgain(err), "a read failed with a code no caller sends again: %v", err)
	}
}

func TestRotationRunsOnItsOwn(t *testing.T) {
	c := newCloud(t, 1, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond))
	store := newMemory()
	s := c.secrets(store, client.WithRotationEvery(100*time.Millisecond))
	require.NoError(t, set(t, s, "k", "n", "v"))

	require.Eventually(t, func() bool {
		raw, err := store.Get(t.Context(), "n")
		if err != nil {
			return false
		}
		sealed := new(keyringv1.Sealed)
		return codec.DecodeNonEmpty(raw, sealed) == nil && sealed.GetVersion() > 1
	}, 30*time.Second, 100*time.Millisecond, "nothing rotated the key on its own")
	got, err := get(t, s, "n")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
}

func TestAServiceBesideAKeyringNodeFindsItFirst(t *testing.T) {
	c := newCloud(t, 1)
	beside := client.New(c.keyed[0])
	t.Cleanup(func() { beside.Close() })
	known := beside.Known()
	require.NotEmpty(t, known)
	require.Equal(t, c.keyed[0].ID(), known[0], "a node serving the keyring finds itself first")

	s, err := beside.Secrets(newMemory(), "cm")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Set(t.Context(), "domain", "key", []byte("ec")))
	got, err := s.Get(t.Context(), "key")
	require.NoError(t, err)
	assert.Equal(t, "ec", string(got))
}

func TestARotationWithTheKeyringGoneIsReported(t *testing.T) {
	c := newCloud(t, 1)
	s := c.secrets(newMemory())
	require.NoError(t, set(t, s, "k", "n", "v"))
	require.NoError(t, c.rings[0].Close())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.Error(t, s.Rotate(ctx))
}

// A secret read is held in memory while the store keeps the record it was opened
// from: read again with no key and no keyring, never answered stale once another
// writer changed the record, gone once deleted or idle past its time.
func TestASecretIsHeldInMemoryUntilItsRecordChanges(t *testing.T) {
	c := newCloud(t, 1)
	clock := newFakeClock()
	store := newMemory()
	s := c.secrets(store, client.WithHotFor(time.Minute), client.WithHoldFor(time.Minute), client.WithClock(clock))
	ctx := t.Context()
	require.NoError(t, set(t, s, "k", "a", "1"))
	require.NoError(t, set(t, s, "k", "b", "1"))
	require.NoError(t, set(t, c.secrets(store), "k", "b", "2"))

	s.Cool()
	for _, r := range c.rings {
		require.NoError(t, r.Close())
	}

	got, err := s.Get(ctx, "a")
	require.NoError(t, err, "a secret held in memory needed its key")
	assert.Equal(t, "1", string(got))
	got[0] = 'x'
	again, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, "1", string(again), "a value handed out was the one held")
	_, err = s.Get(ctx, "b")
	require.Error(t, err, "a record another writer changed was answered from memory")

	require.NoError(t, s.Delete(ctx, "a"))
	_, err = s.Get(ctx, "a")
	require.ErrorIs(t, err, client.ErrNotFound)

	clock.advance(2 * time.Minute)
	s.ForgetIdle(ctx)
	assert.Zero(t, s.Held(), "a value idle past its time stayed in memory")
}

// A client asked while discovery finds no keyring node waits for one as its node's
// retry says, storing and opening, rather than answering that none is reachable.
func TestAClientAskedBeforeTheKeyringIsFoundWaitsForIt(t *testing.T) {
	c := newCloud(t, 1)
	reader := servicetest.New(t, c.mn)
	rpc.SetRetry(reader.Node, rpc.Retry{For: 30 * time.Second})
	require.Empty(t, discovery.Find(reader, client.Protocol).Known())
	met := make(chan error, 1)
	time.AfterFunc(500*time.Millisecond, func() {
		if err := c.mn.LinkAll(); err != nil {
			met <- err
			return
		}
		at := c.keyed[0]
		met <- reader.Host().Connect(context.Background(), at.Host().Peerstore().PeerInfo(at.ID()))
	})
	s, err := client.New(reader).Secrets(newMemory(), "vault")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })

	require.NoError(t, set(t, s, "p/shop/prod", "shop/prod/stripe", "sk_live_123"), "a store answered before the keyring it waits for was found")
	require.NoError(t, <-met)
	got, err := get(t, s, "shop/prod/stripe")
	require.NoError(t, err)
	require.Equal(t, "sk_live_123", string(got))
}
