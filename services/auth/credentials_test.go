package auth

import (
	"context"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/linkcreds"
	statsService "github.com/taubyte/tau/services/stats"
)

const shopRepo = "github.com/acme/shop"

// A link's credentials are kept sealed among auth's secrets, one record per link,
// carrying the hook secret a new one replaced; the cloud's services read them from
// the auth beside them or over p2p.
func TestALinksCredentialsAreKeptSealedAndReadByTheCloudsServices(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	l := links{f.s.secrets}
	_, err := l.Read(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)

	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-1"), "deploy-1", 1))
	rec, err := l.Read(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), rec.GetHookSecret())
	assert.Equal(t, "deploy-1", rec.GetDeployKey())
	assert.Empty(t, rec.GetPreviousHookSecret())
	raw, err := f.s.secrets.List(ctx, linkcreds.Prefix)
	require.NoError(t, err)
	assert.Equal(t, []string{linkcreds.Name("QmShop", shopRepo)}, raw)

	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-2"), "deploy-2", 2))
	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-2"), "deploy-2", 3))
	rec, err = l.Read(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), rec.GetHookSecret())
	assert.Equal(t, []byte("hook-1"), rec.GetPreviousHookSecret(), "the hook secret a new one replaced was not kept")
	assert.EqualValues(t, 2, rec.GetReplacedAt(), "keeping the same secret again moved when it was replaced")

	beside := LinkCredentialsOn(f.n)
	t.Cleanup(func() { beside.Close() })
	got, err := beside.Of(ctx, "QmShop", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	assert.Equal(t, "deploy-2", got.GetDeployKey())
	_, err = beside.Of(ctx, "QmShop", "github.com/acme/other")
	require.ErrorIs(t, err, ErrNoCredentials)

	// A node running no auth reads them from one discovery names.
	n := newNode(t, f.mn, shared{})
	require.NoError(t, f.mn.LinkAll())
	require.NoError(t, n.Host().Connect(ctx, libp2ppeer.AddrInfo{ID: f.n.ID(), Addrs: f.n.Host().Addrs()}))
	*n.finds = append(*n.finds, f.n.ID())
	far := LinkCredentialsOn(n)
	t.Cleanup(func() { far.Close() })
	got, err = far.Of(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), got.GetHookSecret())

	require.NoError(t, l.Drop(ctx, "QmShop", shopRepo))
	_, err = far.Of(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)
}

// Auth says how many of its secrets are sealed under the genesis ring.
func TestAuthReportsItsSecretsOnGenesis(t *testing.T) {
	var snap statsService.Snapshot
	New().Report(&snap)
	assert.Nil(t, snap.TransientSecrets, "an auth never started reported secrets")

	f := newFx(t)
	f.s.Report(&snap)
	assert.Equal(t, f.s.secrets.Transient(), snap.TransientSecrets[Descriptor.Name])
}

// Auth on a node that finds a genesis.yaml and reaches no keyring to seal its secrets
// under starts, and reads none of them until they are kept.
func TestAuthReadsNoGenesisSecretBeforeItIsKept(t *testing.T) {
	n := newNode(t, peertest.Net(t), shared{}, &genesis.File{Key: "unused", Secrets: map[string]map[string]string{Descriptor.Name: {AdminSecret: "hash"}}})
	s := New()
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context(), n))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err := s.keys.Secret(ctx, AdminSecret)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a secret genesis.yaml carries was read before it was kept")
}
