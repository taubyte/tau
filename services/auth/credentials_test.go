package auth

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/genesis"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/orgs"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

const shopRepo = "github.com/acme/shop"

// A link's credentials are kept sealed among auth's secrets, each pair under an id
// of its own, its hook secret and its deploy key each a secret of its own named for
// the link however its repository is spelled; a pair kept beside another touches
// neither, and dropping a pair removes both its credentials and no other's.
func TestALinksCredentialsAreKeptApartEachPairUnderItsOwnID(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	l := links{f.s.secrets}
	_, err := l.HookSecret(ctx, "QmShop", shopRepo, "one")
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = l.DeployKey(ctx, "QmShop", shopRepo, "one")
	require.ErrorIs(t, err, ErrNoCredentials)

	require.NoError(t, rpctest.Sent(t, func() error { return l.Keep(ctx, "QmShop", shopRepo, "one", []byte("hook-1"), "deploy-1") }))
	hook, err := l.HookSecret(ctx, "QmShop", " GitHub.com/Acme/Shop/ ", "one")
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), hook)
	key, err := l.DeployKey(ctx, "QmShop", shopRepo, "one")
	require.NoError(t, err)
	assert.Equal(t, "deploy-1", key)
	names, err := f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	require.Len(t, names, 2, "one secret for each credential")
	assert.ElementsMatch(t, []string{
		credentialName("QmShop", shopRepo, "one", hookSecretPart),
		credentialName("QmShop", shopRepo, "one", deployKeyPart),
	}, names)
	pair := path.Dir(names[0])
	assert.Equal(t, pair, path.Dir(names[1]), "a pair's credentials sit under the pair's id")
	assert.Equal(t, "one", path.Base(pair))
	link := path.Dir(pair)
	assert.Equal(t, linksPrefix+"QmShop", path.Dir(link))
	assert.Len(t, path.Base(link), 64, "a repository is named by its digest")
	assert.NotEqual(t, credentialName("QmShop", shopRepo, "one", deployKeyPart), credentialName("QmOther", shopRepo, "one", deployKeyPart), "two projects sharing a repository share no credentials")
	assert.NotEqual(t, credentialName("QmShop", shopRepo, "one", deployKeyPart), credentialName("QmShop", shopRepo+"-code", "one", deployKeyPart))

	require.NoError(t, rpctest.Sent(t, func() error { return l.Keep(ctx, "QmShop", shopRepo, "two", []byte("hook-2"), "deploy-2") }))
	hook, err = l.HookSecret(ctx, "QmShop", shopRepo, "one")
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), hook, "a pair kept beside another wrote over it")
	hook, err = l.HookSecret(ctx, "QmShop", shopRepo, "two")
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), hook)

	require.NoError(t, l.Drop(ctx, "QmShop", shopRepo, "one"))
	_, err = l.DeployKey(ctx, "QmShop", shopRepo, "one")
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = l.HookSecret(ctx, "QmShop", shopRepo, "one")
	require.ErrorIs(t, err, ErrNoCredentials)
	key, err = l.DeployKey(ctx, "QmShop", shopRepo, "two")
	require.NoError(t, err)
	assert.Equal(t, "deploy-2", key, "dropping a pair took another's")

	require.NoError(t, l.Drop(ctx, "QmShop", shopRepo, "two"))
	names, err = f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	assert.Empty(t, names, "dropping a pair left a credential behind")
}

// noDeployKeys is a store that keeps no deploy key, as a keyring out of reach
// between a pair's two credentials leaves the second unkept.
type noDeployKeys struct{ *sealed }

var errNotKept = errors.New("not kept")

func (s noDeployKeys) Put(ctx context.Context, name string, v []byte) error {
	if strings.HasSuffix(name, "/"+deployKeyPart) {
		return errNotKept
	}
	return s.sealed.Put(ctx, name, v)
}

// A pair whose deploy key is not kept keeps nothing: no link names its hook secret.
func TestAPairKeptInHalfLeavesNothing(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	db, err := kvdbmock.New().New(nil, "half", 0)
	require.NoError(t, err)
	secrets, err := keyring.New(f.n.Peer()).Secrets(noDeployKeys{newSealed(db)}, Descriptor.Name, keyring.WithGenesisFallback())
	require.NoError(t, err)
	t.Cleanup(func() { secrets.Close() })
	l := links{secrets}

	err = rpctest.Sent(t, func() error { return l.Keep(ctx, "QmShop", shopRepo, "one", []byte("hook"), "deploy") })
	require.ErrorIs(t, err, errNotKept)
	names, err := secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	require.Empty(t, names, "a hook secret was kept for a pair no link can name")
}

// The cloud's services read a link's credentials through the client, from the auth
// beside them or over p2p: the pair it serves with, and a relink's by its id while
// forge has yet to prove it. Proven, the relink's pair serves, the hook secret it
// replaced coming with it and the pair it replaced kept whole; unlinked, nothing of
// any is left.
func TestTheCloudsServicesReadALinksCredentialsAndARelinks(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, err := f.s.orgs.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	p, err := f.s.orgs.CreateProject(ctx, "u1", "acme", "", "shop")
	require.NoError(t, err)
	_, err = rpctest.Again(t, func() (orgs.Link, error) {
		return f.s.orgs.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook-1"), "deploy-1")
	})
	require.NoError(t, err)

	beside := authclient.New(f.n).Links()
	t.Cleanup(func() { beside.Close() })
	got, err := rpctest.Again(t, func() (string, error) { return beside.DeployKey(ctx, p.ID, "GitHub.com/Acme/Shop") })
	require.NoError(t, err)
	assert.Equal(t, "deploy-1", got)
	_, err = rpctest.Again(t, func() (string, error) { return beside.DeployKey(ctx, p.ID, "github.com/acme/other") })
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = rpctest.Again(t, func() (*authv1.LinkHookSecret, error) { return beside.HookSecret(ctx, p.ID, "github.com/acme/other") })
	require.ErrorIs(t, err, ErrNoCredentials)

	// A node running no auth reads them from one discovery names, waiting for it past
	// a cut as a node does.
	n := servicetest.Reaching(newNode(t, f.mn, shared{}))
	servicetest.Meet(t, f.mn, n, f.n, Protocol)
	far := authclient.New(n).Links()
	t.Cleanup(func() { far.Close() })
	hookSecret := func() (*authv1.LinkHookSecret, error) {
		return rpctest.Again(t, func() (*authv1.LinkHookSecret, error) { return far.HookSecret(ctx, p.ID, shopRepo) })
	}
	deployKey := func() (string, error) {
		return rpctest.Again(t, func() (string, error) { return far.DeployKey(ctx, p.ID, shopRepo) })
	}
	hook, err := hookSecret()
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), hook.GetSecret())
	assert.Empty(t, hook.GetPrevious())

	require.NoError(t, rpctest.Sent(t, func() error { return beside.Prove(ctx, p.ID, shopRepo) }))
	relinked, err := rpctest.Again(t, func() (orgs.Link, error) {
		return f.s.orgs.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook-2"), "deploy-2")
	})
	require.NoError(t, err)
	require.NotEmpty(t, relinked.Relink)
	hook, err = hookSecret()
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-1"), hook.GetSecret(), "the link stopped serving with its pair before forge proved the relink")
	got, err = deployKey()
	require.NoError(t, err)
	assert.Equal(t, "deploy-1", got)
	hook, err = rpctest.Again(t, func() (*authv1.LinkHookSecret, error) {
		return far.RelinkHookSecret(ctx, p.ID, shopRepo, relinked.Relink)
	})
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), hook.GetSecret())
	got, err = rpctest.Again(t, func() (string, error) { return far.RelinkDeployKey(ctx, p.ID, shopRepo, relinked.Relink) })
	require.NoError(t, err)
	assert.Equal(t, "deploy-2", got)
	_, err = rpctest.Again(t, func() (string, error) { return far.RelinkDeployKey(ctx, p.ID, shopRepo, "not-a-relink") })
	require.ErrorIs(t, err, ErrNoCredentials)

	require.NoError(t, rpctest.Sent(t, func() error { return far.ProveRelink(ctx, p.ID, shopRepo, relinked.Relink) }))
	hook, err = hookSecret()
	require.NoError(t, err)
	assert.Equal(t, []byte("hook-2"), hook.GetSecret())
	assert.Equal(t, []byte("hook-1"), hook.GetPrevious(), "the hook secret replaced went with it")
	assert.NotZero(t, hook.GetReplacedAt())
	got, err = deployKey()
	require.NoError(t, err)
	assert.Equal(t, "deploy-2", got)
	names, err := f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	assert.Len(t, names, 4, "the pair replaced is not kept whole: %v", names)
	assert.Contains(t, names, credentialName(p.ID, shopRepo, relinked.Credentials, deployKeyPart), "the deploy key replaced went")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(rpctest.Sent(t, func() error { return far.ProveRelink(ctx, p.ID, shopRepo, "not-a-relink") })))

	require.NoError(t, f.s.orgs.UnlinkRepository(ctx, "u1", p.ID, shopRepo))
	_, err = hookSecret()
	require.ErrorIs(t, err, ErrNoCredentials)
	_, err = deployKey()
	require.ErrorIs(t, err, ErrNoCredentials)
	names, err = f.s.secrets.List(ctx, linksPrefix)
	require.NoError(t, err)
	assert.Empty(t, names, "unlinking left a credential behind")
}

// A deploy key read from auth carries nothing of the link's hook secret, the one a
// builder is handed being its own message.
func TestADeployKeyCarriesNoHookSecret(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, err := f.s.orgs.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	p, err := f.s.orgs.CreateProject(ctx, "u1", "acme", "", "shop")
	require.NoError(t, err)
	_, err = rpctest.Again(t, func() (orgs.Link, error) {
		return f.s.orgs.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("forge's alone"), "deploy")
	})
	require.NoError(t, err)
	api := f.s.Orgs().Links()
	res, err := api.DeployKey(ctx, connect.NewRequest(&authv1.CredentialsRequest{Project: p.ID, Repository: shopRepo}))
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
	linked := func(project, repository string) ([]*authv1.RepositoryLink, error) {
		return rpctest.Again(t, func() ([]*authv1.RepositoryLink, error) { return links.Linked(ctx, project, repository) })
	}
	ls, err := linked(p.ID, "")
	require.NoError(t, err)
	require.Len(t, ls, 1)
	assert.True(t, ls[0].GetMain())
	assert.Zero(t, ls[0].GetProvenUnix(), "a link is pending until forge proves it")

	require.NoError(t, rpctest.Sent(t, func() error { return links.Prove(ctx, p.ID, "GitHub.com/Acme/Shop") }))
	ls, err = linked("", shopRepo)
	require.NoError(t, err)
	require.Len(t, ls, 1)
	assert.NotZero(t, ls[0].GetProvenUnix())
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(rpctest.Sent(t, func() error { return links.Prove(ctx, p.ID, "github.com/acme/other") })))

	require.NoError(t, rpctest.Sent(t, func() error { return links.KeyRead(ctx, p.ID, shopRepo, true) }))
	ls, err = linked(p.ID, shopRepo)
	require.NoError(t, err)
	assert.NotZero(t, ls[0].GetKeyRefusedUnix(), "forge found the key refused")
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(rpctest.Sent(t, func() error { return links.KeyRead(ctx, p.ID, "github.com/acme/other", true) })))

	role, err := rpctest.Again(t, func() (authclient.Role, error) { return links.Role(ctx, p.ID, "u1") })
	require.NoError(t, err)
	assert.Equal(t, orgs.Owner, role)
	_, err = rpctest.Again(t, func() (authclient.Role, error) { return links.Role(ctx, p.ID, "u2") })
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
