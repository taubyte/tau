package secrets

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
	"github.com/taubyte/tau/services/keyring"
)

func TestASecretOpensWithTheKeyItWasSealedUnder(t *testing.T) {
	c := newCloud(t, 3)
	store := newMemory()
	s := c.secrets(store)
	ctx := t.Context()

	require.NoError(t, s.Set(ctx, "p/shop/prod", "shop/prod/stripe", []byte("sk_live_123")))
	got, err := s.Get(ctx, "shop/prod/stripe")
	require.NoError(t, err)
	assert.Equal(t, "sk_live_123", string(got))

	// The store holds it sealed, naming its key, version and ring.
	raw, err := store.Get(ctx, "shop/prod/stripe")
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sk_live_123")
	sealed := new(keyringv2.Sealed)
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
	require.NoError(t, s.Set(ctx, "p/shop/prod", "shop/prod/db", []byte("user:pass")))
	require.NoError(t, s.Set(ctx, "p/shop/dev", "shop/dev/db", []byte("dev:pass")))
	names, err := s.List(ctx, "shop/prod/")
	require.NoError(t, err)
	assert.Equal(t, []string{"shop/prod/db", "shop/prod/elsewhere", "shop/prod/stripe"}, names)

	require.NoError(t, s.Delete(ctx, "shop/prod/stripe"))
	_, err = s.Get(ctx, "shop/prod/stripe")
	require.ErrorIs(t, err, ErrNotFound)

	// A fresh client with nothing hot opens them from the keyring.
	again := c.secrets(store)
	got, err = again.Get(ctx, "shop/dev/db")
	require.NoError(t, err)
	assert.Equal(t, "dev:pass", string(got))
}

func TestTwoWritersMintingAKeyAtOnceShareOne(t *testing.T) {
	c := newCloud(t, 2)
	store := newMemory()
	a, b := c.secrets(store), c.secrets(store)
	ctx := t.Context()

	var wg sync.WaitGroup
	for i, s := range []*Secrets{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, s.Set(ctx, "auth/signing", []string{"from-a", "from-b"}[i], []byte("value")))
		}()
	}
	wg.Wait()

	// Each opens the other's: one key, the version the keyring kept.
	for _, s := range []*Secrets{a, b} {
		for _, name := range []string{"from-a", "from-b"} {
			got, err := s.Get(ctx, name)
			require.NoError(t, err, name)
			assert.Equal(t, "value", string(got))
		}
	}
	for _, name := range []string{"from-a", "from-b"} {
		raw, err := store.Get(ctx, name)
		require.NoError(t, err)
		sealed := new(keyringv2.Sealed)
		require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
		assert.EqualValues(t, 1, sealed.GetVersion(), "two writers made two keys")
	}
}

func TestRotationMovesSecretsToANewerRingAndDropsTheOldKey(t *testing.T) {
	c := newCloud(t, 2, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond))
	store := newMemory()
	s := c.secrets(store, WithGrace(0))
	ctx := t.Context()

	require.NoError(t, s.Set(ctx, "cm/certs", "leaf-1", []byte("private key")))
	raw, err := store.Get(ctx, "leaf-1")
	require.NoError(t, err)
	before := new(keyringv2.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, before))

	// Once a newer ring is on offer, a pass moves the secret to it.
	var after *keyringv2.Sealed
	require.Eventually(t, func() bool {
		if err := s.Rotate(ctx); err != nil {
			return false
		}
		raw, err := store.Get(ctx, "leaf-1")
		if err != nil {
			return false
		}
		after = new(keyringv2.Sealed)
		return codec.DecodeNonEmpty(raw, after) == nil && after.GetVersion() > before.GetVersion() && after.GetRing() != before.GetRing()
	}, 60*time.Second, 200*time.Millisecond, "the secret was never moved to a newer ring")

	got, err := s.Get(ctx, "leaf-1")
	require.NoError(t, err)
	assert.Equal(t, "private key", string(got))

	// The old version goes from the keyring once nothing is sealed under it.
	ref := &keyringv2.KeyRef{Owner: "vault", Name: []string{"cm", "certs"}}
	require.Eventually(t, func() bool {
		if err := s.Rotate(ctx); err != nil {
			return false
		}
		_, err := s.kr.key(ctx, ref, before.GetVersion())
		return errors.Is(err, errNoKey)
	}, 30*time.Second, 200*time.Millisecond, "the old key was never deleted")
	_, held := s.hotKey(&keyringv2.StoredKey{Ref: ref, Version: before.GetVersion()})
	assert.False(t, held, "the old key stayed in memory")
}

// changing is a Store whose secrets change under every Replace: a value set by
// another node between a rotation's read and its write.
type changing struct{ *memory }

func (changing) Replace(context.Context, string, []byte, []byte) error { return ErrChanged }

func TestARotationNeverOverwritesAValueSetMeanwhile(t *testing.T) {
	c := newCloud(t, 1, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond))
	store := changing{newMemory()}
	s := c.secrets(store, WithGrace(0))
	ctx := t.Context()

	require.NoError(t, s.Set(ctx, "k", "n", []byte("v")))
	raw, err := store.Get(ctx, "n")
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		sk, err := s.kr.key(ctx, &keyringv2.KeyRef{Owner: "vault", Name: []string{"k"}}, 0)
		if err != nil {
			return false
		}
		require.NoError(t, s.Rotate(ctx))
		return sk.GetVersion() > 1
	}, 30*time.Second, 200*time.Millisecond)
	kept, err := store.Get(ctx, "n")
	require.NoError(t, err)
	assert.Equal(t, raw, kept, "a refused Replace was written anyway")

	// And the version that secret is still sealed under is kept in the keyring.
	_, err = s.kr.key(ctx, &keyringv2.KeyRef{Owner: "vault", Name: []string{"k"}}, 1)
	require.NoError(t, err, "a key a secret is sealed under was deleted")
}

func TestAHotKeyIsForgottenOnlyWhileTheKeyringIsHealthy(t *testing.T) {
	c := newCloud(t, 1)
	clock := newFakeClock()
	s := c.secrets(newMemory(), WithHotFor(time.Minute), WithHoldFor(time.Minute), withClock(clock))
	ctx := t.Context()
	ref := &keyringv2.KeyRef{Owner: "vault", Name: []string{"k"}}

	require.NoError(t, s.Set(ctx, "k", "a", []byte("1")))
	clock.advance(30 * time.Second)
	s.forgetIdle(ctx)
	_, held := s.hotKey(&keyringv2.StoredKey{Ref: ref, Version: 1})
	require.True(t, held, "a key in use was forgotten")

	clock.advance(time.Minute)
	s.forgetIdle(ctx)
	_, held = s.hotKey(&keyringv2.StoredKey{Ref: ref, Version: 1})
	require.False(t, held, "an idle key stayed while the keyring was healthy")

	// Hot again, then the keyring goes: the key is held, and its secrets still open.
	_, err := s.Get(ctx, "a")
	require.NoError(t, err)
	for _, r := range c.rings {
		require.NoError(t, r.Close())
	}
	clock.advance(2 * time.Minute)
	s.forgetIdle(ctx)
	got, err := s.Get(ctx, "a")
	require.NoError(t, err, "a key was dropped while the keyring was down")
	assert.Equal(t, "1", string(got))

	// Held, it waits out the hold before asking again.
	clock.advance(30 * time.Second)
	s.forgetIdle(ctx)
	_, held = s.hotKey(&keyringv2.StoredKey{Ref: ref, Version: 1})
	assert.True(t, held)
}

func TestWhatSecretsRefuses(t *testing.T) {
	_, err := New(none{}, newMemory(), "")
	require.ErrorIs(t, err, ErrInvalid)
	_, err = New(none{}, newMemory(), "a/b")
	require.ErrorIs(t, err, ErrInvalid)
	for _, o := range []Option{WithHotFor(0), WithHoldFor(0), WithRotationEvery(0), WithGrace(-1)} {
		_, err := New(none{}, newMemory(), "o", o)
		require.Error(t, err)
	}

	store := newMemory()
	s, err := New(none{}, store, "o")
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	ctx := t.Context()
	require.ErrorIs(t, s.Set(ctx, "k", "", nil), ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "a//b", "n", nil), ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "..", "n", nil), ErrInvalid)
	_, err = s.Get(ctx, "")
	require.ErrorIs(t, err, ErrInvalid)
	require.ErrorIs(t, s.Delete(ctx, ""), ErrInvalid)
	require.ErrorIs(t, s.Set(ctx, "k", "n", []byte("v")), ErrNoKeyring)
	_, err = s.Get(ctx, "absent")
	require.ErrorIs(t, err, ErrNotFound)

	require.NoError(t, store.Put(ctx, "garbled", []byte{0xff, 0xff}))
	_, err = s.Get(ctx, "garbled")
	require.Error(t, err)
	foreign, err := (&keyringv2.Sealed{Key: &keyringv2.KeyRef{Owner: "other", Name: []string{"k"}}, Version: 1}).MarshalVT()
	require.NoError(t, err)
	require.NoError(t, store.Put(ctx, "foreign", foreign))
	_, err = s.Get(ctx, "foreign")
	require.ErrorContains(t, err, "not this service's")
	require.Error(t, s.Rotate(ctx), "a store holding what cannot be read is reported")
}

func TestTheBestRingIsTheOneMostWorthChoosing(t *testing.T) {
	ring := func(id string, threshold, live uint32, age time.Duration) *keyringv2.Ring {
		return &keyringv2.Ring{Id: id, Threshold: threshold, Live: live, Age: age.Nanoseconds()}
	}
	assert.InDelta(t, 1.0, score(ring("a", 1, 2, 0)), 1e-9)
	assert.InDelta(t, 0.6*0.25+0.4, score(ring("a", 1, 1, 0)), 1e-9, "a lone member is the weakest usable")
	assert.InDelta(t, 0.6*0.75+0.4, score(ring("a", 2, 3, 0)), 1e-9)
	assert.InDelta(t, 0.4, score(ring("a", 0, 3, 0)), 1e-9)
	assert.InDelta(t, 1.0, score(ring("a", 1, 2, -time.Hour)), 1e-9)
	assert.Greater(t, score(ring("a", 1, 2, time.Hour)), score(ring("a", 1, 2, 2*time.Hour)))

	assert.Equal(t, "newer", best([]*keyringv2.Ring{ring("older", 1, 2, time.Hour), ring("newer", 1, 2, 0), ring("lone", 1, 1, 0)}).GetId())
	assert.Equal(t, "first", best([]*keyringv2.Ring{ring("first", 1, 2, 0), ring("tie", 1, 2, 0)}).GetId())
	assert.Nil(t, best(nil))
}

func TestASecretWhoseRingLostItsThresholdFailsClosed(t *testing.T) {
	c := newCloud(t, 3)
	store := newMemory()
	require.NoError(t, c.secrets(store).Set(t.Context(), "k", "n", []byte("v")))

	// A client with nothing hot, after two of the ring's three members are gone.
	fresh := c.secrets(store)
	require.NoError(t, c.rings[1].Close())
	require.NoError(t, c.rings[2].Close())
	_, err := fresh.Get(t.Context(), "n")
	require.ErrorContains(t, err, "partial decryptions", "a secret opened below its ring's threshold")
}

func TestRotationRunsOnItsOwn(t *testing.T) {
	c := newCloud(t, 1, keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100*time.Millisecond))
	store := newMemory()
	s := c.secrets(store, WithRotationEvery(100*time.Millisecond), WithGrace(0))
	require.NoError(t, s.Set(t.Context(), "k", "n", []byte("v")))

	require.Eventually(t, func() bool {
		raw, err := store.Get(t.Context(), "n")
		if err != nil {
			return false
		}
		sealed := new(keyringv2.Sealed)
		return codec.DecodeNonEmpty(raw, sealed) == nil && sealed.GetVersion() > 1
	}, 30*time.Second, 100*time.Millisecond, "nothing rotated the key on its own")
	got, err := s.Get(t.Context(), "n")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
}

func TestAServiceBesideAKeyringNodeCallsItDirectly(t *testing.T) {
	c := newCloud(t, 1)
	beside := OnHost(servicetest.As(c.keyed[0], "beside"))
	t.Cleanup(func() { beside.Close() })
	known := beside.Known()
	require.NotEmpty(t, known)
	require.Equal(t, c.keyed[0].ID(), known[0], "a node serving the keyring finds itself first")
	api, err := beside.At(known[0])
	require.NoError(t, err)
	_, isRPC := api.(interface{ Close() error })
	assert.False(t, isRPC)

	s, err := New(beside, newMemory(), "cm")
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
	require.NoError(t, s.Set(t.Context(), "k", "n", []byte("v")))
	require.NoError(t, c.rings[0].Close())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.Error(t, s.Rotate(ctx))
}

func TestASealOpensOnlyWithItsKeyNonceAndBinding(t *testing.T) {
	key, err := newKey()
	require.NoError(t, err)
	nonce, ciphertext, err := seal(key, []byte("v"), []byte("aad"))
	require.NoError(t, err)
	got, err := unseal(key, nonce, ciphertext, []byte("aad"))
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))

	_, err = unseal(key, nonce, ciphertext, []byte("elsewhere"))
	assert.Error(t, err)
	_, err = unseal(key, nonce[:4], ciphertext, []byte("aad"))
	assert.Error(t, err)
	other, err := newKey()
	require.NoError(t, err)
	_, err = unseal(other, nonce, ciphertext, []byte("aad"))
	assert.Error(t, err)
	_, _, err = seal([]byte("short"), []byte("v"), nil)
	assert.Error(t, err)
	_, err = unseal([]byte("short"), nonce, ciphertext, nil)
	assert.Error(t, err)
}

// A secret read is held in memory while the store keeps the record it was opened
// from: read again with no key and no keyring, never answered stale once another
// writer changed the record, gone once deleted or idle past its time.
func TestASecretIsHeldInMemoryUntilItsRecordChanges(t *testing.T) {
	c := newCloud(t, 1)
	clock := newFakeClock()
	store := newMemory()
	s := c.secrets(store, WithHotFor(time.Minute), WithHoldFor(time.Minute), withClock(clock))
	ctx := t.Context()
	require.NoError(t, s.Set(ctx, "k", "a", []byte("1")))
	require.NoError(t, s.Set(ctx, "k", "b", []byte("1")))
	require.NoError(t, c.secrets(store).Set(ctx, "k", "b", []byte("2")))

	s.mu.Lock()
	for name, h := range s.hot {
		clear(h.key)
		delete(s.hot, name)
	}
	s.mu.Unlock()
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
	require.ErrorIs(t, err, ErrNotFound)

	clock.advance(2 * time.Minute)
	s.forgetIdle(ctx)
	s.mu.Lock()
	held := len(s.values)
	s.mu.Unlock()
	assert.Zero(t, held, "a value idle past its time stayed in memory")
}
