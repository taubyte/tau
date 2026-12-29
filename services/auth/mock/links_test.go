package mock

import (
	"errors"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/services/auth/client"
	"github.com/taubyte/tau/services/auth/orgs"
)

const (
	shop = "github.com/acme/shop"
	code = "github.com/acme/shop-code"
)

// served is l, verifying with ids when there are any, served as auth on one
// instance, and auth as a client on another instance reaches it.
func served(t *testing.T, l *Links, ids *Identities) (*client.Client, libp2ppeer.ID) {
	t.Helper()
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	n := l.On(auth.For(t, service.Auth))
	if ids != nil {
		n.Verifying(ids)
	}
	require.Equal(t, service.Auth, n.Descriptor().Name)
	auth.Start(t, service.Auth, n)
	in := servicetest.New(t, mn, auth)
	servicetest.Finds(t, in, client.Protocol, auth.ID())
	return client.New(in), auth.ID()
}

// The mock keeps a link's hook secret and its deploy key apart: each is kept and
// read alone, however the repository is spelled, and each ask of a hook secret is
// recorded as it was asked.
func TestTheMockKeepsALinksHookSecretAndDeployKeyApart(t *testing.T) {
	ctx := t.Context()
	l := NewLinks()
	l.Link("p", shop, code)
	l.KeepHookSecret("p", "GitHub.com/Acme/Shop", &authv1.LinkHookSecret{Secret: []byte("hook")})
	l.KeepDeployKey("p", "GitHub.com/Acme/Shop", "key")
	l.KeepHookSecret("p", code, &authv1.LinkHookSecret{Secret: []byte("code-hook")})
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	hook, err := links.HookSecret(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, []byte("hook"), hook.GetSecret())
	key, err := links.DeployKey(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, "key", key)
	hook, err = links.HookSecret(ctx, "p", code)
	require.NoError(t, err)
	require.Equal(t, []byte("code-hook"), hook.GetSecret())
	_, err = links.DeployKey(ctx, "p", code)
	require.ErrorIs(t, err, client.ErrNoCredentials, "a hook secret kept is no deploy key")
	_, err = links.HookSecret(ctx, "q", "GitHub.com/Acme/Shop")
	require.ErrorIs(t, err, client.ErrNoCredentials)
	require.Equal(t, []Ask{{"p", shop}, {"p", code}, {"q", "GitHub.com/Acme/Shop"}}, l.HookSecretsAsked())

	l.FailOn(AskHookSecret, connect.NewError(connect.CodeUnavailable, errors.New("down")))
	_, err = links.HookSecret(ctx, "p", shop)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	key, err = links.DeployKey(ctx, "p", shop)
	require.NoError(t, err, "a refused hook secret refuses no deploy key")
	require.Equal(t, "key", key)
	l.FailOn(AskDeployKey, errors.New("down"))
	_, err = links.DeployKey(ctx, "p", shop)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err), "an error that is no connect error is internal")
	l.FailOn(AskHookSecret, nil)
	l.FailOn(AskDeployKey, nil)
	_, err = links.HookSecret(ctx, "p", shop)
	require.NoError(t, err)
	_, err = links.DeployKey(ctx, "p", shop)
	require.NoError(t, err)
}

// The mock answers links as auth does: a project's main repository first, a link
// proven or pending, unlinked, proven and its key's read recorded; a user's role and
// a project's names; and a NotFound for any there is none of. Every ask is recorded.
func TestTheMockAnswersLinksRolesAndNamesAsAuthDoes(t *testing.T) {
	ctx := t.Context()
	l := NewLinks()
	l.Link("p", shop, code)
	l.Link("p", "github.com/acme/extra")
	l.Pending("q", "GitHub.com/Acme/Shop")
	l.Grant("p", "u1", orgs.Admin)
	l.Name("p", "acme", "shop")
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	repos := func(ls []*authv1.RepositoryLink) []string {
		var out []string
		for _, k := range ls {
			out = append(out, k.GetProject()+" "+k.GetRepository())
		}
		return out
	}
	ls, err := links.Linked(ctx, "p", "")
	require.NoError(t, err)
	require.Equal(t, []string{"p " + shop, "p " + code, "p github.com/acme/extra"}, repos(ls))
	require.True(t, ls[0].GetMain())
	require.False(t, ls[2].GetMain(), "a project linked again keeps its main repository")
	require.NotZero(t, ls[0].GetProvenUnix())
	ls, err = links.Linked(ctx, "", shop)
	require.NoError(t, err)
	require.Equal(t, []string{"p " + shop, "q " + shop}, repos(ls))
	require.True(t, ls[1].GetMain())
	require.Zero(t, ls[1].GetProvenUnix(), "a pending link is not proven")
	ls, err = links.Linked(ctx, "", "")
	require.NoError(t, err)
	require.Len(t, ls, 4)
	require.Equal(t, []string{"", shop, ""}, l.Asked())
	require.Equal(t, []Ask{{"p", ""}, {"", shop}, {"", ""}}, l.Asks())

	require.False(t, l.Proven("q", shop))
	require.NoError(t, links.Prove(ctx, "q", shop))
	require.True(t, l.Proven("q", shop))
	require.NoError(t, links.Prove(ctx, "q", shop), "a proven link proves again")
	require.True(t, l.Proven("q", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.Prove(ctx, "q", code)))
	require.False(t, l.Proven("q", code))

	require.NoError(t, links.KeyRead(ctx, "p", shop, true))
	require.True(t, l.KeyRefused("p", shop))
	require.NoError(t, links.KeyRead(ctx, "p", shop, true))
	require.True(t, l.KeyRefused("p", shop))
	require.NoError(t, links.KeyRead(ctx, "p", shop, false))
	require.False(t, l.KeyRefused("p", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.KeyRead(ctx, "q", code, true)))
	require.False(t, l.KeyRefused("q", code))
	require.Equal(t, []bool{true, true, false, true}, l.KeyReads())

	role, err := links.Role(ctx, "p", "u1")
	require.NoError(t, err)
	require.Equal(t, client.Admin, role)
	_, err = links.Role(ctx, "p", "u2")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	require.Equal(t, []string{"p u1", "p u2"}, l.RolesAsked())

	org, name, err := links.Named(ctx, "p")
	require.NoError(t, err)
	require.Equal(t, [2]string{"acme", "shop"}, [2]string{org, name})
	_, _, err = links.Named(ctx, "q")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	l.Unlink("p", "GitHub.com/Acme/Shop-Code")
	ls, err = links.Linked(ctx, "p", "")
	require.NoError(t, err)
	require.Equal(t, []string{"p " + shop, "p github.com/acme/extra"}, repos(ls))
}

// Each call the mock answers fails alone with FailOn, and every one with Fail, until
// it is cleared.
func TestTheMockRefusesACallAloneOrEveryCall(t *testing.T) {
	ctx := t.Context()
	l := NewLinks()
	l.Link("p", shop)
	l.KeepHookSecret("p", shop, &authv1.LinkHookSecret{Secret: []byte("hook")})
	l.KeepDeployKey("p", shop, "key")
	l.Grant("p", "u1", orgs.Admin)
	l.Name("p", "acme", "shop")
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	calls := map[Call]func() error{
		AskLinks:      func() error { _, err := links.Linked(ctx, "p", ""); return err },
		AskHookSecret: func() error { _, err := links.HookSecret(ctx, "p", shop); return err },
		AskDeployKey:  func() error { _, err := links.DeployKey(ctx, "p", shop); return err },
		AskRole:       func() error { _, err := links.Role(ctx, "p", "u1"); return err },
		AskProve:      func() error { return links.Prove(ctx, "p", shop) },
		AskKeyRead:    func() error { return links.KeyRead(ctx, "p", shop, false) },
		AskNamed:      func() error { _, _, err := links.Named(ctx, "p"); return err },
	}
	down := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	for call, ask := range calls {
		l.FailOn(call, down)
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(ask()), "call %d refused", call)
		l.FailOn(call, nil)
		require.NoError(t, ask(), "call %d answers again", call)
	}

	l.Fail(down)
	for call, ask := range calls {
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(ask()), "call %d refused with every other", call)
	}
	l.Fail(nil)
	for call, ask := range calls {
		require.NoError(t, ask(), "call %d answers again", call)
	}

	l.FailOn(AskLinks, down)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(links.Prove(ctx, "p", shop)), "a proof answers with the link it proved")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(links.KeyRead(ctx, "p", shop, false)), "a key read answers with the link it read")
}

// The mock keeps a relink of a link beside what it serves with, as auth does: read
// by its id, refused as its call is, and proven, serving, the hook secret replaced
// kept with it. An unlink takes a relink with the link.
func TestTheMockKeepsARelinkUntilItIsProven(t *testing.T) {
	ctx := t.Context()
	l := NewLinks()
	l.Link("p", shop)
	l.KeepHookSecret("p", shop, &authv1.LinkHookSecret{Secret: []byte("hook")})
	l.KeepDeployKey("p", shop, "key")
	l.Relink("q", shop, "r0", []byte("nowhere"), "nowhere")
	l.Relink("p", "GitHub.com/Acme/Shop", "r1", []byte("hook-2"), "key-2")
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	ls, err := links.Linked(ctx, "q", "")
	require.NoError(t, err)
	require.Empty(t, ls, "a relink of no link makes none")
	ls, err = links.Linked(ctx, "p", "")
	require.NoError(t, err)
	require.Len(t, ls, 1)
	require.Equal(t, "r1", ls[0].GetRelink())
	down := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	l.FailOn(AskHookSecret, down)
	_, err = links.RelinkHookSecret(ctx, "p", shop, "r1")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	l.FailOn(AskHookSecret, nil)
	l.FailOn(AskDeployKey, down)
	_, err = links.RelinkDeployKey(ctx, "p", shop, "r1")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	l.FailOn(AskDeployKey, nil)
	l.FailOn(AskProve, down)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(links.ProveRelink(ctx, "p", shop, "r1")))
	l.FailOn(AskProve, nil)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(links.ProveRelink(ctx, "p", code, "r1")), "no link, no relink")
	asked := l.HookSecretsAsked()
	require.NotEmpty(t, asked, "a relink's hook secret asked is an ask of a hook secret")
	for _, a := range asked {
		require.Equal(t, Ask{"p", shop}, a, "a relink's hook secret is asked of its link, asked again only as a read answered Unavailable is")
	}

	require.NoError(t, links.ProveRelink(ctx, "p", shop, "r1"))
	require.False(t, l.KeyRefused("p", shop))
	hook, err := links.HookSecret(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, [2]string{"hook-2", "hook"}, [2]string{string(hook.GetSecret()), string(hook.GetPrevious())})
	key, err := links.DeployKey(ctx, "p", shop)
	require.NoError(t, err)
	require.Equal(t, "key-2", key)

	l.Relink("p", shop, "r2", []byte("hook-3"), "key-3")
	l.Unlink("p", shop)
	l.Link("p", shop)
	_, err = links.RelinkHookSecret(ctx, "p", shop, "r2")
	require.ErrorIs(t, err, client.ErrNoCredentials, "the unlink left the relink")
}

// An ask held by a gate runs once it is released, seeing what happened meanwhile: a
// link unlinked while its proof was in flight answers NotFound.
func TestAHeldAskSeesWhatHappenedWhileItWasHeld(t *testing.T) {
	ctx := t.Context()
	l := NewLinks()
	l.Link("p", shop)
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })

	gate := l.Hold()
	proved := make(chan error, 1)
	go func() { proved <- links.Prove(ctx, "p", shop) }()
	<-gate.Entered()
	l.Unlink("p", shop)
	gate.Release()
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(<-proved))
	require.Equal(t, []string{shop}, l.Asked())
}

// The identities a node verifies with name the user each token was issued to, and
// refuse any other token, or every one while they fail.
func TestTheMocksIdentitiesNameEachTokensUser(t *testing.T) {
	ctx := t.Context()
	ids := NewIdentities()
	ids.Issue("tok", "u1")
	c, at := served(t, NewLinks(), ids)
	callers := c.Identities()
	t.Cleanup(func() { callers.Close() })

	user, err := callers.Caller(ctx, "tok")
	require.NoError(t, err)
	require.Equal(t, "u1", user)
	_, err = callers.Caller(ctx, "bad")
	require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	ids.Fail(errors.New("down"))
	_, err = callers.Caller(ctx, "tok")
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	ids.Fail(nil)

	remote, err := c.At(at)
	require.NoError(t, err)
	t.Cleanup(remote.Close)
	user, err = remote.Caller(ctx, "tok")
	require.NoError(t, err)
	require.Equal(t, "u1", user)
	require.Equal(t, 4, ids.Asked())
}

// A node that never started has nothing to close.
func TestANodeThatNeverStartedClosesCleanly(t *testing.T) {
	require.NoError(t, NewLinks().On(nil).Close())
}

// The mock lists every project it was told of, linked or named, as auth lists every
// org's projects for an operator, and refuses the listing as it refuses its other calls.
func TestTheMockListsEveryProjectItWasToldOf(t *testing.T) {
	l := NewLinks()
	l.Link("p2", "github.com/acme/blog")
	l.Name("p1", "acme", "shop")
	l.Link("p1", "github.com/acme/shop")
	_, h := authv1connect.NewLinkServiceHandler(linkService{l}, codec.Option())
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := authv1connect.NewLinkServiceClient(srv.Client(), srv.URL, codec.Option())

	got, err := c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.NoError(t, err)
	var listed []string
	for _, p := range got.Msg.GetProjects() {
		listed = append(listed, p.GetId()+" "+p.GetOrg()+"/"+p.GetName())
	}
	require.Equal(t, []string{"p1 acme/shop", "p2 /"}, listed, "in the order of their ids, a project never named without a name")

	l.FailOn(AskProjects, connect.NewError(connect.CodeUnavailable, errors.New("down")))
	_, err = c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	l.FailOn(AskProjects, nil)
	_, err = c.Projects(t.Context(), connect.NewRequest(&authv1.AllProjectsRequest{}))
	require.NoError(t, err)
}
