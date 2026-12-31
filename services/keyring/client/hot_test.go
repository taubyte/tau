package client

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
)

// fixedClock is a clock a test moves by hand.
type fixedClock struct{ at time.Time }

func (c *fixedClock) Now() time.Time { return c.at }

// A key used from memory is due to reach the keyring once every hotFor since it
// last did, once; a genesis key, which the keyring stores none of, never is.
func TestAHotKeyReachesTheKeyringOnceEveryHotPeriod(t *testing.T) {
	clock := &fixedClock{at: time.Unix(1_700_000_000, 0)}
	s := &Secrets{clock: clock, hotFor: 10 * time.Minute, hot: map[string]*hotKey{}}
	ref := &keyringv1.KeyRef{Owner: "o", Name: []string{"k"}}
	sk := &keyringv1.StoredKey{Ref: ref, Version: 1, Copy: "aa"}
	genesis := &keyringv1.StoredKey{Ref: ref, Ring: "g", R: []byte("r")}
	s.keep(sk, []byte("k"))
	s.keep(genesis, []byte("g"))

	_, stale, ok := s.held(sk)
	require.True(t, ok)
	assert.False(t, stale, "a key just kept reached the keyring already")
	clock.at = clock.at.Add(10*time.Minute - time.Second)
	_, stale, _ = s.held(sk)
	assert.False(t, stale)
	clock.at = clock.at.Add(time.Second)
	_, stale, _ = s.held(sk)
	assert.True(t, stale, "a key used a hot period from memory did not reach the keyring")
	_, stale, _ = s.held(sk)
	assert.False(t, stale, "a key reached the keyring twice for one period")

	clock.at = clock.at.Add(time.Hour)
	_, stale, ok = s.held(genesis)
	require.True(t, ok)
	assert.False(t, stale, "a genesis key reached a keyring that stores none")

	// Released, a copy is forgotten.
	s.forget(sk)
	_, _, ok = s.held(sk)
	assert.False(t, ok)
}

// A key is ageing once less than a quarter of its lifetime is left.
func TestAKeyIsAgeingInTheLastQuarterOfItsLifetime(t *testing.T) {
	clock := &fixedClock{at: time.Unix(0, 0)}
	s := &Secrets{clock: clock}
	sk := &keyringv1.StoredKey{StoredAt: 0, ExpiresAt: (40 * time.Hour).Nanoseconds()}
	clock.at = time.Unix(0, 0).Add(30*time.Hour - time.Nanosecond)
	assert.False(t, s.ageing(sk))
	clock.at = time.Unix(0, 0).Add(30 * time.Hour)
	assert.True(t, s.ageing(sk))
	assert.False(t, s.ageing(&keyringv1.StoredKey{}), "a key with no lifetime ages")
}
