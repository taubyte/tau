package secrets

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// token is a minted key read back as its hex, named by its first eight digits.
type token struct{}

func (token) Mint() ([]byte, error) {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	return b, err
}

func (token) Parse(raw []byte) (string, string, error) {
	if len(raw) != 16 {
		return "", "", errors.New("not a token")
	}
	h := hex.EncodeToString(raw)
	return h, h[:8], nil
}

// keeping holds what it parses without copying it.
type keeping struct{ token }

func (keeping) Parse(raw []byte) ([]byte, string, error) {
	return raw, hex.EncodeToString(raw)[:8], nil
}

func TestAMintedKeyIsMintedOnceAndReadByEveryNodeByItsID(t *testing.T) {
	c := newCloud(t, 1)
	store := newMemory()
	ctx := t.Context()
	clock := newFakeClock()
	mine := NewMinted[string](c.secrets(store, withClock(clock)), "cloud", "signing", token{})
	theirs := NewMinted[string](c.secrets(store, withClock(clock)), "cloud", "signing", token{})

	id, v, err := mine.Current(ctx)
	require.NoError(t, err)
	again, w, err := theirs.Current(ctx)
	require.NoError(t, err)
	assert.Equal(t, id, again, "a second node minted its own")
	assert.Equal(t, v, w)
	names, err := store.List(ctx, "signing/")
	require.NoError(t, err)
	assert.Len(t, names, 1)

	// A later version, minted by another node: one reading it by its id finds it at
	// once; the newest is taken up once the versions are listed again.
	later := NewMinted[string](c.secrets(store, withClock(clock)), "cloud", "signing", token{})
	raw, err := token{}.Mint()
	require.NoError(t, err)
	_, laterID, err := token{}.Parse(raw)
	require.NoError(t, err)
	require.NoError(t, later.secrets.Set(ctx, "cloud", fmt.Sprintf("signing/%020d-later", clock.Now().Add(recheck).UnixNano()), raw))
	got, err := mine.Named(ctx, laterID)
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(raw), got)
	clock.advance(recheck)
	newest, _, err := theirs.Current(ctx)
	require.NoError(t, err)
	assert.Equal(t, laterID, newest, "the newer version was not taken up")

	all, err := mine.All(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{v, hex.EncodeToString(raw)}, all, "versions, oldest first")
	_, err = mine.Named(ctx, "nobody")
	require.ErrorIs(t, err, ErrNoVersion)
}

func TestAMintedVersionThatDoesNotParseIsReportedAndPassedOver(t *testing.T) {
	c := newCloud(t, 1)
	store := newMemory()
	ctx := t.Context()
	s := c.secrets(store)
	require.NoError(t, s.Set(ctx, "cloud", "signing/00000000000000000001-bad", []byte("short")))

	m := NewMinted[string](s, "cloud", "signing", token{})
	_, _, err := m.Current(ctx)
	require.ErrorContains(t, err, "not a token", "a version that does not parse, and none other, was passed over silently")
	_, err = m.All(ctx)
	require.ErrorContains(t, err, "signing/00000000000000000001-bad")
	_, err = m.Named(ctx, "nobody")
	require.ErrorContains(t, err, "not a token")
	require.NotErrorIs(t, err, ErrNoVersion, "a version that failed to read was said to be none")

	// Nothing can be minted when the keyring cannot keep a key.
	broken, err := New(none{}, newMemory(), "vault")
	require.NoError(t, err)
	t.Cleanup(func() { broken.Close() })
	_, _, err = NewMinted[string](broken, "cloud", "signing", token{}).Current(ctx)
	require.Error(t, err)
}

// What Parse is handed is cleared once it returns, so a kind keeping bytes keeps
// its own copy.
func TestWhatParseIsHandedIsClearedAfter(t *testing.T) {
	c := newCloud(t, 1)
	m := NewMinted[[]byte](c.secrets(newMemory()), "cloud", "kept", keeping{})
	_, v, err := m.Current(t.Context())
	require.NoError(t, err)
	assert.Equal(t, make([]byte, len(v)), v, "the bytes a kind kept without copying were left as they were")
}

// A version another node minted a moment ago is waited for while it replicates: a
// read naming it is answered once it lands, not refused.
func TestAVersionNotYetHereIsWaitedFor(t *testing.T) {
	c := newCloud(t, 1)
	store := newMemory()
	ctx := t.Context()
	clock := newFakeClock()
	mine := NewMinted[string](c.secrets(store, withClock(clock)), "cloud", "signing", token{})
	theirs := NewMinted[string](c.secrets(store, withClock(clock)), "cloud", "signing", token{})
	raw, err := token{}.Mint()
	require.NoError(t, err)
	_, id, err := token{}.Parse(raw)
	require.NoError(t, err)
	landed := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		landed <- theirs.secrets.Set(ctx, "cloud", fmt.Sprintf("signing/%020d-arriving", clock.Now().UnixNano()), raw)
	}()
	got, err := mine.Named(ctx, id)
	require.NoError(t, err, "a version on its way was refused")
	require.Equal(t, hex.EncodeToString(raw), got)
	require.NoError(t, <-landed)
}

// Waiting is bounded: a read finding no place among those waiting is refused at
// once, and one whose caller goes away stops.
func TestWaitingForAVersionIsBounded(t *testing.T) {
	c := newCloud(t, 1)
	m := NewMinted[string](c.secrets(newMemory()), "cloud", "signing", token{})
	for range waitingMax {
		m.waiting <- struct{}{}
	}
	start := time.Now()
	_, err := m.Named(t.Context(), "nobody")
	require.ErrorIs(t, err, ErrNoVersion)
	require.Less(t, time.Since(start), arrival/2, "a read past the cap waited")
	for range waitingMax {
		<-m.waiting
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = m.Named(ctx, "nobody")
	require.ErrorIs(t, err, ErrNoVersion)
	require.Less(t, time.Since(start), arrival/2, "a read outlived its caller")
}
