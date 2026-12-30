package client_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/services/keyring/client"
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
	mine := client.NewMinted[string](c.secrets(store, client.WithClock(clock)), "cloud", "signing", token{})
	theirs := client.NewMinted[string](c.secrets(store, client.WithClock(clock)), "cloud", "signing", token{})

	id, v, err := current(t, mine)
	require.NoError(t, err)
	again, w, err := current(t, theirs)
	require.NoError(t, err)
	assert.Equal(t, id, again, "a second node minted its own")
	assert.Equal(t, v, w)
	names, err := store.List(ctx, "signing/")
	require.NoError(t, err)
	assert.Len(t, names, 1)

	// A later version, minted by another node: one reading it by its id finds it at
	// once; the newest is taken up once the versions are listed again.
	later := c.secrets(store, client.WithClock(clock))
	raw, err := token{}.Mint()
	require.NoError(t, err)
	_, laterID, err := token{}.Parse(raw)
	require.NoError(t, err)
	require.NoError(t, set(t, later, "cloud", fmt.Sprintf("signing/%020d-later", clock.Now().Add(client.Recheck).UnixNano()), string(raw)))
	got, err := named(t, mine, laterID)
	require.NoError(t, err)
	assert.Equal(t, hex.EncodeToString(raw), got)
	clock.advance(client.Recheck)
	newest, _, err := current(t, theirs)
	require.NoError(t, err)
	assert.Equal(t, laterID, newest, "the newer version was not taken up")

	all, err := rpctest.Again(t, func() ([]string, error) { return mine.All(ctx) })
	require.NoError(t, err)
	assert.Equal(t, []string{v, hex.EncodeToString(raw)}, all, "versions, oldest first")
	_, err = named(t, mine, "nobody")
	require.ErrorIs(t, err, client.ErrNoVersion)
}

// mintedNow is one answer of Current.
type mintedNow[T any] struct {
	id string
	v  T
}

// current is m.Current, sent again as its callers send it.
func current[T any](t *testing.T, m *client.Minted[T]) (string, T, error) {
	got, err := rpctest.Again(t, func() (mintedNow[T], error) {
		id, v, err := m.Current(t.Context())
		return mintedNow[T]{id, v}, err
	})
	return got.id, got.v, err
}

// named is m.Named, sent again as its callers send it.
func named[T any](t *testing.T, m *client.Minted[T], id string) (T, error) {
	return rpctest.Again(t, func() (T, error) { return m.Named(t.Context(), id) })
}

func TestAMintedVersionThatDoesNotParseIsReportedAndPassedOver(t *testing.T) {
	c := newCloud(t, 1)
	store := newMemory()
	ctx := t.Context()
	s := c.secrets(store)
	require.NoError(t, set(t, s, "cloud", "signing/00000000000000000001-bad", "short"))

	m := client.NewMinted[string](s, "cloud", "signing", token{})
	_, _, err := current(t, m)
	require.ErrorContains(t, err, "not a token", "a version that does not parse, and none other, was passed over silently")
	_, err = rpctest.Again(t, func() ([]string, error) { return m.All(ctx) })
	require.ErrorContains(t, err, "signing/00000000000000000001-bad")
	_, err = named(t, m, "nobody")
	require.ErrorContains(t, err, "not a token")
	require.NotErrorIs(t, err, client.ErrNoVersion, "a version that failed to read was said to be none")

	// Nothing can be minted when the keyring cannot keep a key.
	broken, err := alone(t).Secrets(newMemory(), "vault")
	require.NoError(t, err)
	t.Cleanup(func() { broken.Close() })
	_, _, err = client.NewMinted[string](broken, "cloud", "signing", token{}).Current(ctx)
	require.Error(t, err)
}

// unavailable is a store a read of one name is answered Unavailable from, the
// times it is told to.
type unavailable struct {
	*memory
	mu    sync.Mutex
	name  string
	times int
}

func (u *unavailable) Get(ctx context.Context, name string) ([]byte, error) {
	u.mu.Lock()
	failing := name == u.name && u.times > 0
	if failing {
		u.times--
	}
	u.mu.Unlock()
	if failing {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the store is out"))
	}
	return u.memory.Get(ctx, name)
}

// A newer version the network kept from being read is no reason to trust the older
// for the rest of the interval: the next Current lists the versions again.
func TestANewerVersionTheNetworkFailedIsReadAgainAtTheNextCurrent(t *testing.T) {
	c := newCloud(t, 1)
	store := &unavailable{memory: newMemory()}
	clock := newFakeClock()
	s := c.secrets(store, client.WithClock(clock))
	m := client.NewMinted[string](s, "cloud", "signing", token{})
	first, _, err := current(t, m)
	require.NoError(t, err)

	raw, err := token{}.Mint()
	require.NoError(t, err)
	_, newer, err := token{}.Parse(raw)
	require.NoError(t, err)
	name := fmt.Sprintf("signing/%020d-newer", clock.Now().Add(time.Second).UnixNano())
	require.NoError(t, set(t, c.secrets(store.memory, client.WithClock(clock)), "cloud", name, string(raw)))
	store.mu.Lock()
	store.name, store.times = name, 1
	store.mu.Unlock()

	clock.advance(client.Recheck)
	id, _, err := current(t, m)
	require.NoError(t, err)
	require.Equal(t, first, id, "the version read while the newer one failed")
	id, _, err = current(t, m)
	require.NoError(t, err)
	require.Equal(t, newer, id, "the older version was trusted after the newer one failed to read")
}

// What Parse is handed is cleared once it returns, so a kind keeping bytes keeps
// its own copy.
func TestWhatParseIsHandedIsClearedAfter(t *testing.T) {
	c := newCloud(t, 1)
	m := client.NewMinted[[]byte](c.secrets(newMemory()), "cloud", "kept", keeping{})
	_, v, err := current(t, m)
	require.NoError(t, err)
	assert.Equal(t, make([]byte, len(v)), v, "the bytes a kind kept without copying were left as they were")
}

// A version another node minted a moment ago is waited for while it replicates: a
// read naming it is answered once it lands, not refused.
func TestAVersionNotYetHereIsWaitedFor(t *testing.T) {
	c := newCloud(t, 1)
	store := newMemory()
	clock := newFakeClock()
	mine := client.NewMinted[string](c.secrets(store, client.WithClock(clock)), "cloud", "signing", token{})
	theirs := c.secrets(store, client.WithClock(clock))
	raw, err := token{}.Mint()
	require.NoError(t, err)
	_, id, err := token{}.Parse(raw)
	require.NoError(t, err)
	landed := make(chan error, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		landed <- set(t, theirs, "cloud", fmt.Sprintf("signing/%020d-arriving", clock.Now().UnixNano()), string(raw))
	}()
	got, err := named(t, mine, id)
	require.NoError(t, err, "a version on its way was refused")
	require.Equal(t, hex.EncodeToString(raw), got)
	require.NoError(t, <-landed)
}

// Waiting is bounded: a read finding no place among those waiting is refused at
// once, and one whose caller goes away stops.
func TestWaitingForAVersionIsBounded(t *testing.T) {
	c := newCloud(t, 1)
	m := client.NewMinted[string](c.secrets(newMemory()), "cloud", "signing", token{})
	for range client.WaitingMax {
		m.Waiting() <- struct{}{}
	}
	start := time.Now()
	_, err := m.Named(t.Context(), "nobody")
	require.ErrorIs(t, err, client.ErrNoVersion)
	require.Less(t, time.Since(start), client.Arrival/2, "a read past the cap waited")
	for range client.WaitingMax {
		<-m.Waiting()
	}

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start = time.Now()
	_, err = m.Named(ctx, "nobody")
	require.ErrorIs(t, err, client.ErrNoVersion)
	require.Less(t, time.Since(start), client.Arrival/2, "a read outlived its caller")
}
