package auth

import (
	"context"
	"path"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/genesis"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/orgs"
)

const shopRepo = "github.com/acme/shop"

// A link's credentials are kept sealed among auth's secrets, its hook secret and its
// deploy key each a secret of its own named for the link however its repository is
// spelled, the hook secret carrying the one a new one replaced; the cloud's services
// read each alone, from the auth beside them or over p2p, and dropping the link
// removes both.
func TestALinksCredentialsAreKeptApartAndReadByTheCloudsServices(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	l := links{f.s.secrets}
	_, err := l.HookSecret(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = l.DeployKey(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)

	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-1"), "deploy-1", 1))
	hook, err := l.HookSecret(ctx, "QmShop", " GitHub.com/Acme/Shop/ ")
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), hook.GetSecret())
	assert.Empty(t, hook.GetPrevious())
	key, err := l.DeployKey(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, "deploy-1", key.GetKey())
	names, err := f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	require.Len(t, names, 2, "one secret for each credential")
	assert.ElementsMatch(t, []string{
		credentialName("QmShop", shopRepo, hookSecretPart),
		credentialName("QmShop", shopRepo, deployKeyPart),
	}, names)
	link := path.Dir(names[0])
	assert.Equal(t, link, path.Dir(names[1]), "a link's credentials sit under the link's name")
	assert.Equal(t, linksPrefix+"QmShop", path.Dir(link))
	assert.Len(t, path.Base(link), 64, "a repository is named by its digest")
	assert.NotEqual(t, credentialName("QmShop", shopRepo, deployKeyPart), credentialName("QmOther", shopRepo, deployKeyPart), "two projects sharing a repository share no credentials")
	assert.NotEqual(t, credentialName("QmShop", shopRepo, deployKeyPart), credentialName("QmShop", shopRepo+"-code", deployKeyPart))

	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-2"), "deploy-2", 2))
	require.NoError(t, l.Keep(ctx, "QmShop", shopRepo, []byte("hook-2"), "deploy-2", 3))
	hook, err = l.HookSecret(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), hook.GetSecret())
	assert.Equal(t, []byte("hook-1"), hook.GetPrevious(), "the hook secret a new one replaced was not kept")
	assert.EqualValues(t, 2, hook.GetReplacedAt(), "keeping the same secret again moved when it was replaced")

	beside := authclient.New(f.n).Links()
	t.Cleanup(func() { beside.Close() })
	got, err := beside.DeployKey(ctx, "QmShop", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	assert.Equal(t, "deploy-2", got)
	_, err = beside.DeployKey(ctx, "QmShop", "github.com/acme/other")
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = beside.HookSecret(ctx, "QmShop", "github.com/acme/other")
	require.ErrorIs(t, err, ErrNoCredentials)

	// A node running no auth reads them from one discovery names.
	n := newNode(t, f.mn, shared{})
	servicetest.Meet(t, f.mn, n, f.n, Protocol)
	far := authclient.New(n).Links()
	t.Cleanup(func() { far.Close() })
	farHook, err := far.HookSecret(ctx, "QmShop", shopRepo)
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), farHook.GetSecret())

	require.NoError(t, l.Drop(ctx, "QmShop", shopRepo))
	_, err = far.HookSecret(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = far.DeployKey(ctx, "QmShop", shopRepo)
	require.ErrorIs(t, err, ErrNoCredentials)
	names, err = f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	assert.Empty(t, names, "dropping a link left a credential behind")
}

// A deploy key read from auth carries nothing of the link's hook secret, the one a
// builder is handed being its own message.
func TestADeployKeyCarriesNoHookSecret(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	require.NoError(t, links{f.s.secrets}.Keep(ctx, "QmShop", shopRepo, []byte("forge's alone"), "deploy", 1))
	api := f.s.Orgs().Links()
	res, err := api.DeployKey(ctx, connect.NewRequest(&authv1.CredentialsRequest{Project: "QmShop", Repository: shopRepo}))
	require.NoError(t, err)
	raw, err := res.Msg.MarshalVT()
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "forge's alone")
	assert.Equal(t, "deploy", res.Msg.GetKey())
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

	links := authclient.New(f.n).Links()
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
