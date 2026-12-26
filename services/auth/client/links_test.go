package client_test

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
)

const (
	shop = "github.com/acme/shop"
	code = "github.com/acme/shop-code"
)

// served is kept, verifying with ids, served as auth on one instance, and auth as a
// client on another instance reaches it.
func served(t *testing.T, kept *mock.Links, ids *mock.Identities) (*client.Client, libp2ppeer.ID) {
	t.Helper()
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	auth.Start(t, service.Auth, kept.On(auth.For(t, service.Auth)).Verifying(ids))
	in := servicetest.New(t, mn, auth)
	servicetest.Finds(t, in, client.Protocol, auth.ID())
	return client.New(in), auth.ID()
}

// A link's hook secret and its deploy key are each read alone, however the
// repository is spelled; a link none is kept for is ErrNoCredentials, and an auth
// that cannot answer never is.
func TestALinksHookSecretAndDeployKeyAreReadEachAlone(t *testing.T) {
	ctx := t.Context()
	kept := mock.NewLinks()
	kept.Link("p", shop, code)
	kept.KeepHookSecret("p", shop, &authv1.LinkHookSecret{Secret: []byte("hook"), Previous: []byte("old"), ReplacedAt: 7})
	kept.KeepDeployKey("p", shop, "key")
	kept.KeepHookSecret("p", code, &authv1.LinkHookSecret{Secret: []byte("code-hook")})
	c, _ := served(t, kept, mock.NewIdentities())
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	hook, err := links.HookSecret(ctx, "p", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Equal(t, []byte("hook"), hook.GetSecret())
	require.Equal(t, []byte("old"), hook.GetPrevious(), "with the secret it replaced")
	require.EqualValues(t, 7, hook.GetReplacedAt())
	key, err := links.DeployKey(ctx, "p", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Equal(t, "key", key)

	_, err = links.DeployKey(ctx, "p", code)
	require.ErrorIs(t, err, client.ErrNoCredentials, "a hook secret kept is no deploy key")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = links.HookSecret(ctx, "q", shop)
	require.ErrorIs(t, err, client.ErrNoCredentials)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	down := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	kept.FailOn(mock.AskHookSecret, down)
	_, err = links.HookSecret(ctx, "p", shop)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NotErrorIs(t, err, client.ErrNoCredentials, "an auth that cannot answer said nothing is kept")
	key, err = links.DeployKey(ctx, "p", shop)
	require.NoError(t, err, "the deploy key is read apart from the hook secret")
	require.Equal(t, "key", key)

	kept.FailOn(mock.AskDeployKey, down)
	_, err = links.DeployKey(ctx, "p", shop)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NotErrorIs(t, err, client.ErrNoCredentials, "an auth that cannot answer said nothing is kept")
}

// Each other call carries auth's answer: a project's or a repository's links, a
// user's role, a project's names, a proof and a key read, and auth's error for one
// there is none of.
// A relink's credentials are read by the id its link names, each alone, and proving
// them has them serve; once proven, the id names what the link serves with.
func TestARelinksCredentialsAreReadByTheirIDAndProven(t *testing.T) {
	ctx := t.Context()
	kept := mock.NewLinks()
	kept.Link("p", shop)
	kept.KeepHookSecret("p", shop, &authv1.LinkHookSecret{Secret: []byte("hook")})
	kept.KeepDeployKey("p", shop, "key")
	kept.Relink("p", shop, "r1", []byte("hook-2"), "key-2")
	c, _ := served(t, kept, mock.NewIdentities())
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	ls, err := links.Linked(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, "r1", ls[0].GetRelink())
	hook, err := links.RelinkHookSecret(ctx, "p", "GitHub.com/Acme/Shop", "r1")
	require.NoError(t, err)
	require.Equal(t, []byte("hook-2"), hook.GetSecret())
	key, err := links.RelinkDeployKey(ctx, "p", shop, "r1")
	require.NoError(t, err)
	require.Equal(t, "key-2", key)
	_, err = links.RelinkHookSecret(ctx, "p", shop, "r0")
	require.ErrorIs(t, err, client.ErrNoCredentials)
	_, err = links.RelinkDeployKey(ctx, "p", shop, "r0")
	require.ErrorIs(t, err, client.ErrNoCredentials)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.ProveRelink(ctx, "p", shop, "r0")))

	require.NoError(t, links.ProveRelink(ctx, "p", shop, "r1"))
	hook, err = links.HookSecret(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, [2]string{"hook-2", "hook"}, [2]string{string(hook.GetSecret()), string(hook.GetPrevious())})
	key, err = links.RelinkDeployKey(ctx, "p", shop, "r1")
	require.NoError(t, err, "the id names the credentials the link serves with now")
	require.Equal(t, "key-2", key)
	hook, err = links.RelinkHookSecret(ctx, "p", shop, "r1")
	require.NoError(t, err)
	require.Equal(t, []byte("hook-2"), hook.GetSecret())
	require.NoError(t, links.ProveRelink(ctx, "p", shop, "r1"), "a relink proven proves again as nothing")
}

func TestLinksCarryAuthsAnswers(t *testing.T) {
	ctx := t.Context()
	kept := mock.NewLinks()
	kept.Link("p", shop, code)
	kept.Pending("q", shop)
	kept.Grant("p", "u1", orgs.Admin)
	kept.Name("p", "acme", "shop")
	c, _ := served(t, kept, mock.NewIdentities())
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	ls, err := links.Linked(ctx, "p", "")
	require.NoError(t, err)
	require.Len(t, ls, 2)
	require.Equal(t, shop, ls[0].GetRepository())
	require.True(t, ls[0].GetMain(), "a project's main repository first")
	ls, err = links.Linked(ctx, "", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Len(t, ls, 2, "a repository's links, in every project")
	ls, err = links.Linked(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, ls, 3)

	role, err := links.Role(ctx, "p", "u1")
	require.NoError(t, err)
	require.Equal(t, client.Admin, role)
	_, err = links.Role(ctx, "p", "u2")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	org, name, err := links.Named(ctx, "p")
	require.NoError(t, err)
	require.Equal(t, [2]string{"acme", "shop"}, [2]string{org, name})
	_, _, err = links.Named(ctx, "q")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	require.False(t, kept.Proven("q", shop))
	require.NoError(t, links.Prove(ctx, "q", shop))
	require.True(t, kept.Proven("q", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.Prove(ctx, "q", code)))

	require.NoError(t, links.KeyRead(ctx, "p", shop, true))
	require.True(t, kept.KeyRefused("p", shop))
	require.NoError(t, links.KeyRead(ctx, "p", shop, false))
	require.False(t, kept.KeyRefused("p", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.KeyRead(ctx, "q", code, true)))

	kept.FailOn(mock.AskLinks, connect.NewError(connect.CodeUnavailable, errors.New("down")))
	_, err = links.Linked(ctx, "p", "")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// Who a token was issued to is asked of the auth node discovery finds, or of one
// node by its id.
func TestACallerIsWhoAuthSaysTheTokenWasIssuedTo(t *testing.T) {
	ctx := t.Context()
	ids := mock.NewIdentities()
	ids.Issue("tok", "u1")
	c, at := served(t, mock.NewLinks(), ids)
	callers := c.Identities()
	t.Cleanup(func() { callers.Close() })

	user, err := callers.Caller(ctx, "tok")
	require.NoError(t, err)
	require.Equal(t, "u1", user)
	_, err = callers.Caller(ctx, "bad")
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	remote, err := c.At(at)
	require.NoError(t, err)
	t.Cleanup(remote.Close)
	user, err = remote.Caller(ctx, "tok")
	require.NoError(t, err)
	require.Equal(t, "u1", user)
}
