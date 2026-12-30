package client_test

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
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
	rpc.SetRetry(in.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	servicetest.Finds(t, in, client.Protocol, auth.ID())
	return client.New(in), auth.ID()
}

// reachFor is how long a caller that must get through waits for an auth node it
// cannot reach yet: longer than the network's longest cut.
const reachFor = 3 * time.Second

// sending is links called as the cloud's services call them: an answer the contract
// says to send again is sent again.
type sending struct {
	t *testing.T
	l *client.Links
}

func (s sending) HookSecret(project, repository string) (*authv1.LinkHookSecret, error) {
	return rpctest.Again(s.t, func() (*authv1.LinkHookSecret, error) { return s.l.HookSecret(s.t.Context(), project, repository) })
}

func (s sending) RelinkHookSecret(project, repository, credentials string) (*authv1.LinkHookSecret, error) {
	return rpctest.Again(s.t, func() (*authv1.LinkHookSecret, error) {
		return s.l.RelinkHookSecret(s.t.Context(), project, repository, credentials)
	})
}

func (s sending) DeployKey(project, repository string) (string, error) {
	return rpctest.Again(s.t, func() (string, error) { return s.l.DeployKey(s.t.Context(), project, repository) })
}

func (s sending) RelinkDeployKey(project, repository, credentials string) (string, error) {
	return rpctest.Again(s.t, func() (string, error) { return s.l.RelinkDeployKey(s.t.Context(), project, repository, credentials) })
}

func (s sending) Linked(project, repository string) ([]*authv1.RepositoryLink, error) {
	return rpctest.Again(s.t, func() ([]*authv1.RepositoryLink, error) { return s.l.Linked(s.t.Context(), project, repository) })
}

func (s sending) Role(project, user string) (client.Role, error) {
	return rpctest.Again(s.t, func() (client.Role, error) { return s.l.Role(s.t.Context(), project, user) })
}

func (s sending) Named(project string) (org, name string, err error) {
	err = rpctest.Sent(s.t, func() (err error) {
		org, name, err = s.l.Named(s.t.Context(), project)
		return err
	})
	return org, name, err
}

func (s sending) Prove(project, repository string) error {
	return rpctest.Sent(s.t, func() error { return s.l.Prove(s.t.Context(), project, repository) })
}

func (s sending) ProveRelink(project, repository, credentials string) error {
	return rpctest.Sent(s.t, func() error { return s.l.ProveRelink(s.t.Context(), project, repository, credentials) })
}

func (s sending) KeyRead(project, repository string, refused bool) error {
	return rpctest.Sent(s.t, func() error { return s.l.KeyRead(s.t.Context(), project, repository, refused) })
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
	sent := sending{t, links}

	hook, err := sent.HookSecret("p", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Equal(t, []byte("hook"), hook.GetSecret())
	require.Equal(t, []byte("old"), hook.GetPrevious(), "with the secret it replaced")
	require.EqualValues(t, 7, hook.GetReplacedAt())
	key, err := sent.DeployKey("p", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Equal(t, "key", key)

	_, err = sent.DeployKey("p", code)
	require.ErrorIs(t, err, client.ErrNoCredentials, "a hook secret kept is no deploy key")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	_, err = sent.HookSecret("q", shop)
	require.ErrorIs(t, err, client.ErrNoCredentials)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	down := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	kept.FailOn(mock.AskHookSecret, down)
	_, err = links.HookSecret(ctx, "p", shop)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.NotErrorIs(t, err, client.ErrNoCredentials, "an auth that cannot answer said nothing is kept")
	key, err = sent.DeployKey("p", shop)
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
	kept := mock.NewLinks()
	kept.Link("p", shop)
	kept.KeepHookSecret("p", shop, &authv1.LinkHookSecret{Secret: []byte("hook")})
	kept.KeepDeployKey("p", shop, "key")
	kept.Relink("p", shop, "r1", []byte("hook-2"), "key-2")
	c, _ := served(t, kept, mock.NewIdentities())
	links := c.Links()
	t.Cleanup(func() { links.Close() })
	sent := sending{t, links}

	ls, err := sent.Linked("p", shop)
	require.NoError(t, err)
	require.Equal(t, "r1", ls[0].GetRelink())
	hook, err := sent.RelinkHookSecret("p", "GitHub.com/Acme/Shop", "r1")
	require.NoError(t, err)
	require.Equal(t, []byte("hook-2"), hook.GetSecret())
	key, err := sent.RelinkDeployKey("p", shop, "r1")
	require.NoError(t, err)
	require.Equal(t, "key-2", key)
	_, err = sent.RelinkHookSecret("p", shop, "r0")
	require.ErrorIs(t, err, client.ErrNoCredentials)
	_, err = sent.RelinkDeployKey("p", shop, "r0")
	require.ErrorIs(t, err, client.ErrNoCredentials)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.ProveRelink("p", shop, "r0")))

	require.NoError(t, sent.ProveRelink("p", shop, "r1"))
	hook, err = sent.HookSecret("p", shop)
	require.NoError(t, err)
	require.Equal(t, [2]string{"hook-2", "hook"}, [2]string{string(hook.GetSecret()), string(hook.GetPrevious())})
	key, err = sent.RelinkDeployKey("p", shop, "r1")
	require.NoError(t, err, "the id names the credentials the link serves with now")
	require.Equal(t, "key-2", key)
	hook, err = sent.RelinkHookSecret("p", shop, "r1")
	require.NoError(t, err)
	require.Equal(t, []byte("hook-2"), hook.GetSecret())
	require.NoError(t, sent.ProveRelink("p", shop, "r1"), "a relink proven proves again as nothing")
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
	sent := sending{t, links}

	ls, err := sent.Linked("p", "")
	require.NoError(t, err)
	require.Len(t, ls, 2)
	require.Equal(t, shop, ls[0].GetRepository())
	require.True(t, ls[0].GetMain(), "a project's main repository first")
	ls, err = sent.Linked("", "GitHub.com/Acme/Shop")
	require.NoError(t, err)
	require.Len(t, ls, 2, "a repository's links, in every project")
	ls, err = sent.Linked("", "")
	require.NoError(t, err)
	require.Len(t, ls, 3)

	role, err := sent.Role("p", "u1")
	require.NoError(t, err)
	require.Equal(t, client.Admin, role)
	_, err = sent.Role("p", "u2")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	org, name, err := sent.Named("p")
	require.NoError(t, err)
	require.Equal(t, [2]string{"acme", "shop"}, [2]string{org, name})
	_, _, err = sent.Named("q")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	require.False(t, kept.Proven("q", shop))
	require.NoError(t, sent.Prove("q", shop))
	require.True(t, kept.Proven("q", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.Prove("q", code)))

	require.NoError(t, sent.KeyRead("p", shop, true))
	require.True(t, kept.KeyRefused("p", shop))
	require.NoError(t, sent.KeyRead("p", shop, false))
	require.False(t, kept.KeyRefused("p", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.KeyRead("q", code, true)))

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

	user, err := rpctest.Again(t, func() (string, error) { return callers.Caller(ctx, "tok") })
	require.NoError(t, err)
	require.Equal(t, "u1", user)
	_, err = rpctest.Again(t, func() (string, error) { return callers.Caller(ctx, "bad") })
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))

	remote, err := c.At(at)
	require.NoError(t, err)
	t.Cleanup(remote.Close)
	user, err = rpctest.Again(t, func() (string, error) { return remote.Caller(ctx, "tok") })
	require.NoError(t, err)
	require.Equal(t, "u1", user)
}
