package auth

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/linkcreds"
	authclient "github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/orgs"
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

	beside := authclient.LinksOn(f.n)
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
	far := authclient.LinksOn(n)
	t.Cleanup(func() { far.Close() })
	got, err = far.Of(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), got.GetHookSecret())

	require.NoError(t, l.Drop(ctx, "QmShop", shopRepo))
	_, err = far.Of(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)
}

// The cloud's own services read a project's links and a user's role on it from auth,
// and forge marks a link proven there.
func TestTheCloudsServicesReadLinksAndProveThem(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, err := f.s.orgs.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	p, err := f.s.orgs.Import(ctx, "u1", "acme", "", "shop", shopRepo)
	require.NoError(t, err)

	links := authclient.LinksOn(f.n)
	t.Cleanup(func() { links.Close() })
	ls, err := links.Linked(ctx, p.ID, "")
	require.NoError(t, err)
	require.Len(t, ls, 1)
	assert.True(t, ls[0].GetMain())
	assert.Zero(t, ls[0].GetProvenUnix(), "a link is pending until forge proves it")

	require.NoError(t, links.Prove(ctx, p.ID, "GitHub.com/Acme/Shop"))
	ls, err = links.Linked(ctx, "", shopRepo)
	require.NoError(t, err)
	require.Len(t, ls, 1)
	assert.NotZero(t, ls[0].GetProvenUnix())
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(links.Prove(ctx, p.ID, "github.com/acme/other")))

	require.NoError(t, links.KeyRead(ctx, p.ID, shopRepo, true))
	ls, err = links.Linked(ctx, p.ID, shopRepo)
	require.NoError(t, err)
	assert.NotZero(t, ls[0].GetKeyRefusedUnix(), "forge found the key refused")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(links.KeyRead(ctx, p.ID, "github.com/acme/other", true)))

	role, err := links.Role(ctx, p.ID, "u1")
	require.NoError(t, err)
	assert.Equal(t, orgs.Owner, role)
	_, err = links.Role(ctx, p.ID, "u2")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "no role is no project")
}

// Auth on a node that finds a genesis.yaml and reaches no keyring to seal its secrets
// under starts, and reads none of them until they are kept.
func TestAuthReadsNoGenesisSecretBeforeItIsKept(t *testing.T) {
	n := newNode(t, peertest.Net(t), shared{}, &genesis.File{Key: "unused", Secrets: map[string]map[string]string{Descriptor.Name: {AdminSecret: "hash"}}})
	s, err := New(n)
	require.NoError(t, err)
	t.Cleanup(func() { s.Close() })
	require.NoError(t, s.Start(t.Context()))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, err = s.keys.Secret(ctx, AdminSecret)
	require.ErrorIs(t, err, context.DeadlineExceeded, "a secret genesis.yaml carries was read before it was kept")
}
