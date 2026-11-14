package vault

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv2 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v2"
	vaultv2 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/keyring"
)

func TestASecretIsSetAndReadFromAnyVaultNode(t *testing.T) {
	c := newCloud(t, 2)
	writer, reader := c.client(), c.beside(1)
	ctx := t.Context()

	require.NoError(t, writer.Set(ctx, "shop", "prod", "stripe", []byte("sk_live_123")))
	got, err := writer.Secret(ctx, "shop", "prod", "stripe")
	require.NoError(t, err)
	assert.Equal(t, "sk_live_123", string(got))

	// The other vault node holds it once its database has the write: its secrets
	// replicate, their keys come from the keyring.
	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && string(got) == "sk_live_123"
	}, 30*time.Second, 50*time.Millisecond, "the second vault node never served the secret")

	// What the vault keeps is sealed under the project environment's key: on this
	// node once the write, made through whichever node answered, has reached it.
	var keys []string
	require.Eventually(t, func() bool {
		keys, err = c.vaults[0].db.List(ctx, "/shop/prod/stripe/")
		return err == nil && len(keys) == 1
	}, 30*time.Second, 50*time.Millisecond)
	raw, err := c.vaults[0].db.Get(ctx, keys[0])
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "sk_live_123")
	sealed := new(keyringv2.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
	assert.Equal(t, []string{"shop", "prod"}, sealed.GetKey().GetName())
	assert.Equal(t, "vault", sealed.GetKey().GetOwner())

	// Whichever vault node answers, once the writes have reached it: the vault's
	// database is replicated, not a single order.
	require.NoError(t, writer.Set(ctx, "shop", "prod", "db", []byte("user:pass")))
	require.NoError(t, writer.Set(ctx, "shop", "dev", "db", []byte("dev")))
	listed := func(want ...string) func() bool {
		return func() bool {
			names, err := writer.List(ctx, "shop", "prod")
			return err == nil && assert.ObjectsAreEqual(want, names)
		}
	}
	require.Eventually(t, listed("db", "stripe"), 30*time.Second, 50*time.Millisecond)

	require.NoError(t, writer.Delete(ctx, "shop", "prod", "stripe"))
	require.Eventually(t, listed("db"), 30*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		_, err := c.client().Secret(ctx, "shop", "prod", "stripe")
		return errors.Is(err, ErrNotSet)
	}, 30*time.Second, 50*time.Millisecond, "a deleted secret was still served")
}

func TestAReaderKeepsASecretUntilItChanges(t *testing.T) {
	c := newCloud(t, 1)
	reader, writer := c.client(), c.client()
	ctx := t.Context()

	require.NoError(t, writer.Set(ctx, "shop", "prod", "token", []byte("v1")))
	got, err := reader.Secret(ctx, "shop", "prod", "token")
	require.NoError(t, err)
	require.Equal(t, "v1", string(got))
	reader.mu.Lock()
	_, kept := reader.cache["shop/prod/token"]
	reader.mu.Unlock()
	require.True(t, kept, "a secret read under a session was not kept")

	// Set again elsewhere, the vault tells the reader, which reads it afresh.
	require.NoError(t, writer.Set(ctx, "shop", "prod", "token", []byte("v2")))
	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "token")
		return err == nil && string(got) == "v2"
	}, 30*time.Second, 50*time.Millisecond, "the reader kept a secret that changed")

	// Deleted, likewise.
	require.NoError(t, writer.Delete(ctx, "shop", "prod", "token"))
	require.Eventually(t, func() bool {
		_, err := reader.Secret(ctx, "shop", "prod", "token")
		return err != nil
	}, 30*time.Second, 50*time.Millisecond, "the reader kept a deleted secret")

	// A resource that ends forgets what it read.
	require.NoError(t, writer.Set(ctx, "shop", "prod", "other", []byte("x")))
	_, err = reader.Secret(ctx, "shop", "prod", "other")
	require.NoError(t, err)
	reader.Forget("shop", "prod", "other")
	reader.mu.Lock()
	_, kept = reader.cache["shop/prod/other"]
	reader.mu.Unlock()
	assert.False(t, kept)
}

func TestASessionThatEndsDropsWhatWasBoundToIt(t *testing.T) {
	c := newCloud(t, 1, withBeat(50*time.Millisecond))
	reader := c.client()
	ctx := t.Context()
	require.NoError(t, c.beside(0).Set(ctx, "shop", "prod", "token", []byte("v")))
	_, err := reader.Secret(ctx, "shop", "prod", "token")
	require.NoError(t, err)

	require.NoError(t, c.vaults[0].Close())
	require.Eventually(t, func() bool {
		reader.mu.Lock()
		defer reader.mu.Unlock()
		return len(reader.cache) == 0
	}, 30*time.Second, 20*time.Millisecond, "a secret bound to a session that ended was kept")
}

func TestAClientBesideAVaultCallsItDirectly(t *testing.T) {
	c := newCloud(t, 1)
	local := c.beside(0)
	ctx := t.Context()
	require.NoError(t, local.Set(ctx, "p", "e", "n", []byte("v")))
	got, err := local.Secret(ctx, "p", "e", "n")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
	local.mu.Lock()
	assert.Empty(t, local.conns, "a client beside its vault opened a stream")
	local.mu.Unlock()

	// It is told of changes as a remote reader is.
	require.NoError(t, c.client().Set(ctx, "p", "e", "n", []byte("v2")))
	require.Eventually(t, func() bool {
		got, err := local.Secret(ctx, "p", "e", "n")
		return err == nil && string(got) == "v2"
	}, 30*time.Second, 50*time.Millisecond)
}

func TestTheVaultRefusesWhatItCannotUse(t *testing.T) {
	c := newCloud(t, 1)
	h := &vaultHandler{c.vaults[0]}
	ctx := t.Context()

	for _, bad := range []*vaultv2.Ref{{}, {Project: "p", Environment: "e"}, {Project: "p/x", Environment: "e", Name: "n"}, {Project: "p", Environment: "..", Name: "n"}} {
		_, err := h.Set(ctx, connect.NewRequest(&vaultv2.SetRequest{Ref: bad}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", bad)
		_, err = h.Get(ctx, connect.NewRequest(bad))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		_, err = h.Delete(ctx, connect.NewRequest(bad))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	_, err := h.List(ctx, connect.NewRequest(&vaultv2.Scope{Project: "p"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	got, err := h.Get(ctx, connect.NewRequest(&vaultv2.Ref{Project: "p", Environment: "e", Name: "absent"}))
	require.NoError(t, err)
	assert.False(t, got.Msg.GetFound())

	// A Get naming a session that does not exist is answered and bound to nothing.
	req := connect.NewRequest(&vaultv2.Ref{Project: "p", Environment: "e", Name: "absent"})
	req.Header().Set(sessionHeader, "no-such-session")
	got, err = h.Get(ctx, req)
	require.NoError(t, err)
	assert.Empty(t, got.Header().Get(boundHeader))

	require.Error(t, New(withBeat(0)).Start(ctx, nil), "a session that never beats")
	require.NoError(t, c.vaults[0].Close())
	require.NoError(t, c.vaults[0].Close(), "closing twice is nothing")
	_, err = h.Set(ctx, connect.NewRequest(&vaultv2.SetRequest{Ref: &vaultv2.Ref{Project: "p", Environment: "e", Name: "n"}}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Delete(ctx, connect.NewRequest(&vaultv2.Ref{Project: "p", Environment: "e", Name: "n"}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAClientWithNoVaultToAskSaysSo(t *testing.T) {
	alone := servicetest.New(t, peertest.Net(t))
	lone := NewClient(servicetest.As(alone, "client"))
	t.Cleanup(func() { lone.Close() })
	_, err := lone.Secret(t.Context(), "p", "e", "n")
	require.ErrorIs(t, err, ErrNoVault)
	require.ErrorIs(t, lone.Set(t.Context(), "p", "e", "n", nil), ErrNoVault)
	_, err = lone.List(t.Context(), "p", "e")
	require.ErrorIs(t, err, ErrNoVault)
}

// store tests run over a real replicated database on one node.
func newStore(t *testing.T, clock Clock) *store {
	t.Helper()
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	db, err := pkgkvdb.Open(p, "vault-test", pkgkvdb.WithLogger(logging.Logger("vault-test")))
	require.NoError(t, err)
	t.Cleanup(db.Close)
	return &store{db: db, clock: clock}
}

type tick struct{ at time.Time }

func (c *tick) Now() time.Time { c.at = c.at.Add(time.Millisecond); return c.at }

func TestTheStoreKeepsTheNewestWriteAndReplaceNeverOverwritesANewerOne(t *testing.T) {
	s := newStore(t, &tick{at: time.Unix(1_700_000_000, 0)})
	ctx := t.Context()

	_, err := s.Get(ctx, "p/e/n")
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.ErrorIs(t, s.Replace(ctx, "p/e/n", nil, []byte("x")), secrets.ErrChanged)

	require.NoError(t, s.Put(ctx, "p/e/n", []byte("one")))
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("two")))
	got, err := s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "two", string(got))
	all, err := s.entries(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Len(t, all, 1, "an older write was not pruned")

	// A rotation that read "two" while "three" was set rewrites only the entry it
	// read; "three" still wins.
	readEntry, read, err := s.newest(ctx, "p/e/n")
	require.NoError(t, err)
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("three")))
	require.ErrorIs(t, s.Replace(ctx, "p/e/n", read, []byte("two, resealed")), secrets.ErrChanged)
	require.NoError(t, s.db.Put(ctx, readEntry.key, []byte("two, resealed")), "even a late rewrite of the entry it read")
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "three", string(got))

	require.NoError(t, s.Replace(ctx, "p/e/n", []byte("three"), []byte("three, resealed")))
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "three, resealed", string(got))

	require.NoError(t, s.Delete(ctx, "p/e/n"))
	_, err = s.Get(ctx, "p/e/n")
	require.ErrorIs(t, err, secrets.ErrNotFound)
	require.NoError(t, s.Put(ctx, "p/e/n", []byte("back")))
	got, err = s.Get(ctx, "p/e/n")
	require.NoError(t, err)
	assert.Equal(t, "back", string(got), "a set after a delete was lost to it")

	require.NoError(t, s.Put(ctx, "p/e/m", []byte("m")))
	require.NoError(t, s.Put(ctx, "p/f/x", []byte("x")))
	require.NoError(t, s.Delete(ctx, "p/e/gone"))
	require.NoError(t, s.db.Put(ctx, "/p/e/stray", []byte("not an entry")))
	names, err := s.List(ctx, "p/e/")
	require.NoError(t, err)
	assert.Equal(t, []string{"p/e/m", "p/e/n"}, names)
}

func TestAnEntryKeyIsReadOnlyWhenItIsOne(t *testing.T) {
	for _, k := range []string{"/n/x", "/n/00000000000000000001", "/n/0000000000000000000a-id", "/n/00000000000000000001-", "/n/a/00000000000000000001-id", "/m/00000000000000000001-id"} {
		_, ok := parseEntry("/n/", k)
		assert.False(t, ok, k)
	}
	e, ok := parseEntry("/n/", "/n/00000000000000000002-ab-deleted")
	require.True(t, ok)
	assert.True(t, e.deleted)
	assert.Equal(t, "ab", e.id)
	assert.True(t, e.after(entry{writtenAt: 1}))
	assert.True(t, e.after(entry{writtenAt: 2, id: "aa"}))

	_, ok = refOfEntry("p/e/n")
	assert.False(t, ok)
	r, ok := refOfEntry("/p/e/n/00000000000000000001-ab")
	require.True(t, ok)
	assert.Equal(t, "p/e/n", refKey(r))
}

func TestABindingFiresOnceAndASessionHoldsABoundedNumber(t *testing.T) {
	w := newWatches(time.Second)
	s, err := w.open()
	require.NoError(t, err)
	r := &vaultv2.Ref{Project: "p", Environment: "e", Name: "n"}
	require.True(t, w.bind(s.id, r))
	w.Put("p/e/n/00000000000000000001-ab", nil)
	assert.Len(t, s.take(), 1)
	w.Delete("p/e/n/00000000000000000002-ab")
	assert.Empty(t, s.take(), "a binding fired twice")
	w.Put("not an entry", nil)
	assert.False(t, w.bind("no-such-session", r))

	for i := range maxBound {
		require.True(t, w.bind(s.id, &vaultv2.Ref{Project: "p", Environment: "e", Name: strconv.Itoa(i)}))
	}
	assert.False(t, w.bind(s.id, &vaultv2.Ref{Project: "p", Environment: "e", Name: "one-too-many"}), "a session held more than it may")
	assert.True(t, w.bind(s.id, &vaultv2.Ref{Project: "p", Environment: "e", Name: "0"}), "binding what it holds again is no more")
	w.close(s)
	assert.Empty(t, w.bound, "a closed session left bindings")
}

func TestEachEnvironmentsKeyRotatesAndItsSecretsKeepTheirValues(t *testing.T) {
	c := newCloudWith(t, 1,
		[]keyring.Option{keyring.WithRingEvery(time.Second), keyring.WithMinInterval(0), keyring.WithReconcileEvery(100 * time.Millisecond)},
		WithSecrets(secrets.WithRotationEvery(100*time.Millisecond), secrets.WithGrace(0)))
	cl := c.client()
	ctx := t.Context()
	require.NoError(t, cl.Set(ctx, "shop", "prod", "token", []byte("v")))

	sealedVersion := func() uint64 {
		keys, err := c.vaults[0].db.List(ctx, "/shop/prod/token/")
		if err != nil || len(keys) != 1 {
			return 0
		}
		raw, err := c.vaults[0].db.Get(ctx, keys[0])
		if err != nil {
			return 0
		}
		sealed := new(keyringv2.Sealed)
		if codec.DecodeNonEmpty(raw, sealed) != nil {
			return 0
		}
		return sealed.GetVersion()
	}
	require.Eventually(t, func() bool { return sealedVersion() > 1 }, 30*time.Second, 100*time.Millisecond, "the environment's key never rotated")
	got, err := c.client().Secret(ctx, "shop", "prod", "token")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
}

func TestAVaultNodeThatCannotOpenAKeyRefusesRatherThanSayingNotSet(t *testing.T) {
	c := newCloud(t, 2)
	ctx := t.Context()
	_, err := (&vaultHandler{c.vaults[0]}).Set(ctx, connect.NewRequest(&vaultv2.SetRequest{Ref: &vaultv2.Ref{Project: "shop", Environment: "prod", Name: "token"}, Value: []byte("v")}))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		keys, err := c.vaults[1].db.List(ctx, "/shop/prod/token/")
		return err == nil && len(keys) == 1
	}, 30*time.Second, 50*time.Millisecond, "the write never replicated")

	for _, k := range c.keyrings {
		require.NoError(t, k.Close())
	}
	cold, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err = (&vaultHandler{c.vaults[1]}).Get(cold, connect.NewRequest(&vaultv2.Ref{Project: "shop", Environment: "prod", Name: "token"}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a secret whose key could not be opened was answered")
}

// failing is the vault's database failing every read and write.
type failing struct{ kvdb.Instance }

func (failing) Get(context.Context, string) ([]byte, error)    { return nil, errFailing }
func (failing) Put(context.Context, string, []byte) error      { return errFailing }
func (failing) Delete(context.Context, string) error           { return errFailing }
func (failing) List(context.Context, string) ([]string, error) { return nil, errFailing }

var errFailing = errors.New("the database is failing")

// listing lists one entry it then fails to read or write.
type listing struct{ failing }

func (listing) List(_ context.Context, prefix string) ([]string, error) {
	return []string{prefix + "00000000000000000001-ab"}, nil
}

func TestAStoreWhoseDatabaseFailsSaysSo(t *testing.T) {
	ctx := t.Context()
	for _, db := range []kvdb.Instance{failing{}, listing{}} {
		s := &store{db: db, clock: systemClock{}}
		_, err := s.Get(ctx, "p/e/n")
		assert.ErrorIs(t, err, errFailing)
		assert.ErrorIs(t, s.Put(ctx, "p/e/n", []byte("v")), errFailing)
		assert.ErrorIs(t, s.Delete(ctx, "p/e/n"), errFailing)
		assert.ErrorIs(t, s.Replace(ctx, "p/e/n", nil, []byte("v")), errFailing)
	}
	_, err := (&store{db: failing{}}).List(ctx, "p/")
	assert.ErrorIs(t, err, errFailing)
}
