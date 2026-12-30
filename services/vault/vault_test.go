package vault

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/keyring/keyringtest"
	vaultclient "github.com/taubyte/tau/services/vault/client"
)

func TestASecretIsSetAndReadFromAnyVaultNode(t *testing.T) {
	c := newCloud(t, 2)
	writer, reader := c.client(), c.beside(1)
	ctx := t.Context()

	// A client reads through whichever vault node its session is on, so it reads its
	// own write once the write has reached that node.
	require.NoError(t, set(t, writer, "shop", "prod", "stripe", "sk_live_123"))
	require.Eventually(t, func() bool {
		got, err := writer.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && string(got) == "sk_live_123"
	}, 30*time.Second, 50*time.Millisecond, "the writer never read its own write")

	// The other vault node holds it once its database has the write: its secrets
	// replicate, their keys come from the keyring.
	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && string(got) == "sk_live_123"
	}, 30*time.Second, 50*time.Millisecond, "the second vault node never served the secret")

	// What the vault keeps is sealed under the project environment's key: on this
	// node once the write, made through whichever node answered, has reached it. A
	// write sent again is an entry of its own, which prunes the one before.
	var raw []byte
	require.Eventually(t, func() bool {
		keys, err := c.vaults[0].db.List(ctx, "/shop/prod/stripe/")
		if err != nil || len(keys) != 1 {
			return false
		}
		raw, err = c.vaults[0].db.Get(ctx, keys[0])
		return err == nil
	}, 30*time.Second, 50*time.Millisecond)
	assert.NotContains(t, string(raw), "sk_live_123")
	sealed := new(keyringv1.Sealed)
	require.NoError(t, codec.DecodeNonEmpty(raw, sealed))
	assert.Equal(t, []string{"shop", "prod"}, sealed.GetKey().GetName())
	assert.Equal(t, "vault", sealed.GetKey().GetOwner())

	// Whichever vault node answers, once the writes have reached it: the vault's
	// database is replicated, not a single order.
	require.NoError(t, set(t, writer, "shop", "prod", "db", "user:pass"))
	require.NoError(t, set(t, writer, "shop", "dev", "db", "dev"))
	listed := func(want ...string) func() bool {
		return func() bool {
			names, err := writer.List(ctx, "shop", "prod")
			return err == nil && assert.ObjectsAreEqual(want, names)
		}
	}
	require.Eventually(t, listed("db", "stripe"), 30*time.Second, 50*time.Millisecond)

	require.NoError(t, unset(t, writer, "shop", "prod", "stripe"))
	require.Eventually(t, listed("db"), 30*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool {
		_, err := c.client().Secret(ctx, "shop", "prod", "stripe")
		return errors.Is(err, vaultclient.ErrNotSet)
	}, 30*time.Second, 50*time.Millisecond, "a deleted secret was still served")
}

func TestAReaderKeepsASecretUntilItChanges(t *testing.T) {
	c := newCloud(t, 1)
	reader, writer := c.client(), c.client()
	ctx := t.Context()

	require.NoError(t, set(t, writer, "shop", "prod", "token", "v1"))
	// What a reader holds is bound to its session, which a fault can end: the read
	// is made again until one ran with the network intact.
	for {
		require.Eventually(t, func() bool { return reader.Sessions() == 1 }, 30*time.Second, 20*time.Millisecond, "the reader never held a session")
		before := c.faults()
		got, err := secret(t, reader, "shop", "prod", "token")
		require.NoError(t, err)
		require.Equal(t, "v1", got)
		cached := reader.Cached()
		if c.faults() == before {
			require.Equal(t, 1, cached, "a secret read under a session was not cached")
			break
		}
	}

	// Set again elsewhere, the vault tells the reader, which reads it afresh.
	require.NoError(t, set(t, writer, "shop", "prod", "token", "v2"))
	require.Eventually(t, func() bool {
		got, err := reader.Secret(ctx, "shop", "prod", "token")
		return err == nil && string(got) == "v2"
	}, 30*time.Second, 50*time.Millisecond, "the reader kept a secret that changed")

	// Deleted, likewise.
	require.NoError(t, unset(t, writer, "shop", "prod", "token"))
	require.Eventually(t, func() bool {
		_, err := reader.Secret(ctx, "shop", "prod", "token")
		return errors.Is(err, vaultclient.ErrNotSet)
	}, 30*time.Second, 50*time.Millisecond, "the reader kept a deleted secret")

	// A resource that ends forgets what it read: what it holds is counted while the
	// network leaves its session be.
	require.NoError(t, set(t, writer, "shop", "prod", "other", "x"))
	for {
		before := c.faults()
		_, err := secret(t, reader, "shop", "prod", "other")
		require.NoError(t, err)
		cached := reader.Cached()
		reader.Forget("shop", "prod", "other")
		left := reader.Cached()
		if c.faults() == before {
			assert.Equal(t, cached-1, left, "a forgotten secret stayed")
			break
		}
		assert.LessOrEqual(t, left, cached, "forgetting a secret held more")
	}
}

func TestASessionThatEndsDropsWhatWasBoundToIt(t *testing.T) {
	c := newCloud(t, 1, withBeat(50*time.Millisecond))
	reader := c.client()
	ctx := t.Context()
	require.NoError(t, set(t, c.beside(0), "shop", "prod", "token", "v"))
	require.Eventually(t, func() bool {
		_, err := reader.Secret(ctx, "shop", "prod", "token")
		return err == nil && reader.Watched() == 1
	}, 30*time.Second, 20*time.Millisecond, "the reader never held the secret bound to a session")

	require.NoError(t, c.vaults[0].Close())
	require.Eventually(t, func() bool { return reader.Cached() == 0 }, 30*time.Second, 20*time.Millisecond,
		"a secret bound to a session that ended was kept")
}

// A client on a vault's own node reaches it over the route the node keeps to itself.
func TestAClientOnAVaultsNodeReachesIt(t *testing.T) {
	c := newCloud(t, 1)
	local := c.beside(0)
	ctx := t.Context()
	require.NoError(t, set(t, local, "p", "e", "n", "v"))
	got, err := secret(t, local, "p", "e", "n")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
	assert.True(t, local.Dialled(c.nodes[0].ID()), "the vault on this node was not the one reached")

	// It is told of changes as a remote reader is.
	require.NoError(t, set(t, c.client(), "p", "e", "n", "v2"))
	require.Eventually(t, func() bool {
		got, err := local.Secret(ctx, "p", "e", "n")
		return err == nil && string(got) == "v2"
	}, 30*time.Second, 50*time.Millisecond)
}

func TestTheVaultRefusesWhatItCannotUse(t *testing.T) {
	c := newCloud(t, 1)
	h := &vaultHandler{c.vaults[0]}
	ctx := t.Context()

	for _, bad := range []*vaultv1.Ref{{}, {Project: "p", Environment: "e"}, {Project: "p/x", Environment: "e", Name: "n"}, {Project: "p", Environment: "..", Name: "n"}} {
		_, err := h.Set(ctx, connect.NewRequest(&vaultv1.SetRequest{Ref: bad}))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", bad)
		_, err = h.Get(ctx, connect.NewRequest(bad))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		_, err = h.Delete(ctx, connect.NewRequest(bad))
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	}
	_, err := h.List(ctx, connect.NewRequest(&vaultv1.Scope{Project: "p"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	got, err := h.Get(ctx, connect.NewRequest(&vaultv1.Ref{Project: "p", Environment: "e", Name: "absent"}))
	require.NoError(t, err)
	assert.False(t, got.Msg.GetFound())

	// A Get naming a session that does not exist is answered and bound to nothing.
	req := connect.NewRequest(&vaultv1.Ref{Project: "p", Environment: "e", Name: "absent"})
	req.Header().Set(protocolcache.SessionHeader, "no-such-session")
	req.Header().Set(protocolcache.EntryHeader, "1")
	got, err = h.Get(ctx, req)
	require.NoError(t, err)
	assert.False(t, protocolcache.WasBound(got.Header(), nil))

	_, err = New(servicetest.As(c.nodes[0], Descriptor.Name), withBeat(0))
	require.Error(t, err, "a session that never beats")
	c.nodes[0].Configure(Descriptor.Name, func(any) error { return errors.New("not a section") })
	_, err = New(servicetest.As(c.nodes[0], Descriptor.Name))
	require.ErrorContains(t, err, "not a section")
	require.NoError(t, c.vaults[0].Close())
	require.NoError(t, c.vaults[0].Close(), "closing twice is nothing")
	_, err = h.Set(ctx, connect.NewRequest(&vaultv1.SetRequest{Ref: &vaultv1.Ref{Project: "p", Environment: "e", Name: "n"}}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = h.Delete(ctx, connect.NewRequest(&vaultv1.Ref{Project: "p", Environment: "e", Name: "n"}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAClientWithNoVaultToAskSaysSo(t *testing.T) {
	alone := servicetest.New(t, peertest.Net(t))
	lone := vaultclient.New(alone.Node)
	t.Cleanup(func() { lone.Close() })
	_, err := lone.Secret(t.Context(), "p", "e", "n")
	require.ErrorIs(t, err, vaultclient.ErrUnreachable)
	require.ErrorIs(t, lone.Set(t.Context(), "p", "e", "n", nil), vaultclient.ErrUnreachable)
	_, err = lone.List(t.Context(), "p", "e")
	require.ErrorIs(t, err, vaultclient.ErrUnreachable)
}

// A read of a secret depends on every entry of it, and on no other secret's.
func TestASecretsReadDependsOnItsEntries(t *testing.T) {
	d := dependsOn(&vaultv1.Ref{Project: "p", Environment: "e", Name: "n"})
	assert.True(t, d.Covers("p/e/n/00000000000000000001-ab"), "a write the database's observer hears")
	assert.True(t, d.Covers("/p/e/n/00000000000000000002-ab-deleted"))
	assert.False(t, d.Covers("p/e/nn/00000000000000000001-ab"), "another secret sharing its name's start")
	assert.False(t, d.Covers("p/e/00000000000000000001-ab"))
}

func TestEachEnvironmentsKeyRotatesAndItsSecretsKeepTheirValues(t *testing.T) {
	var grace time.Duration
	c := newCloudWith(t, 1,
		[]keyringtest.Option{keyringtest.Rotating(time.Second)},
		Config{RotateEvery: 100 * time.Millisecond, Grace: &grace})
	cl := c.client()
	ctx := t.Context()
	require.NoError(t, set(t, cl, "shop", "prod", "token", "v"))

	sealedVersion := func() uint64 {
		keys, err := c.vaults[0].db.List(ctx, "/shop/prod/token/")
		if err != nil || len(keys) != 1 {
			return 0
		}
		raw, err := c.vaults[0].db.Get(ctx, keys[0])
		if err != nil {
			return 0
		}
		sealed := new(keyringv1.Sealed)
		if codec.DecodeNonEmpty(raw, sealed) != nil {
			return 0
		}
		return sealed.GetVersion()
	}
	require.Eventually(t, func() bool { return sealedVersion() > 1 }, 30*time.Second, 100*time.Millisecond, "the environment's key never rotated")
	got, err := secret(t, c.client(), "shop", "prod", "token")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
}

func TestAVaultNodeThatCannotOpenAKeyRefusesRatherThanSayingNotSet(t *testing.T) {
	c := newCloud(t, 2)
	ctx := t.Context()
	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := (&vaultHandler{c.vaults[0]}).Set(ctx, connect.NewRequest(&vaultv1.SetRequest{Ref: &vaultv1.Ref{Project: "shop", Environment: "prod", Name: "token"}, Value: []byte("v")}))
		return err
	}))
	require.Eventually(t, func() bool {
		keys, err := c.vaults[1].db.List(ctx, "/shop/prod/token/")
		return err == nil && len(keys) == 1
	}, 30*time.Second, 50*time.Millisecond, "the write never replicated")

	for _, k := range c.keyrings {
		require.NoError(t, k.Close())
	}
	cold, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_, err := (&vaultHandler{c.vaults[1]}).Get(cold, connect.NewRequest(&vaultv1.Ref{Project: "shop", Environment: "prod", Name: "token"}))
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a secret whose key could not be opened was answered")
}

// A guest's grant names its secret by handle: one set is its value, one not set is
// the guest's own "nothing is set", and a handle naming no secret is refused.
func TestAGuestReadsTheSecretItsGrantNames(t *testing.T) {
	c := newCloud(t, 1)
	reader := c.client()
	ctx := t.Context()
	require.NoError(t, set(t, c.beside(0), "shop", "prod", "token", "v"))

	grant := func(name string) ([]byte, error) {
		return rpctest.Again(t, func() ([]byte, error) {
			return reader.SecretFor(ctx, invoke.Grant{Handle: specs.Handle("shop", "prod", name)})
		})
	}
	got, err := grant("token")
	require.NoError(t, err)
	assert.Equal(t, "v", string(got))
	_, err = grant("absent")
	require.ErrorIs(t, err, invokesecret.ErrNotSet)
	_, err = reader.SecretFor(ctx, invoke.Grant{Handle: "not a handle"})
	require.ErrorContains(t, err, "does not address a secret")
}
