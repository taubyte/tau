package mock

import (
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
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

// between is the two nodes served puts the mock and its client on.
type between struct {
	mn       *peer.Mocknet
	in, auth libp2ppeer.ID
}

// intact runs step until a run of it has the network make no fault between the two
// nodes, telling check after each run whether it did. What the mock records of a
// step is what was asked of it, exactly, only on such a run: a stream reset or an
// answer lost has a call sent again, or never asked.
func (b between) intact(step func(), check func(intact bool)) {
	for {
		faulted := b.mn.Faulted(b.in, b.auth)
		step()
		ok := b.mn.Faulted(b.in, b.auth) == faulted
		check(ok)
		if ok {
			return
		}
	}
}

// recorded checks what the mock recorded of a step: want on a run the network carried
// intact, and on any other none but asks the step made.
func recorded[T comparable](t *testing.T, intact bool, got, want []T) {
	t.Helper()
	if intact {
		require.Equal(t, want, got)
		return
	}
	for _, g := range got {
		require.Contains(t, want, g, "an ask the test did not make")
	}
}

// served is l, verifying with ids when there are any, served as auth on one
// instance, and auth as a client on another instance reaches it.
func served(t *testing.T, l *Links, ids *Identities) (*client.Client, between) {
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
	rpc.SetRetry(in.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	servicetest.Finds(t, in, client.Protocol, auth.ID())
	return client.New(in), between{mn: mn, in: in.ID(), auth: auth.ID()}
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
	c, at := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })
	sent := sending{t, links}

	var asked int
	at.intact(func() {
		asked = len(l.HookSecretsAsked())
		hook, err := sent.HookSecret("p", shop)
		require.NoError(t, err)
		require.Equal(t, []byte("hook"), hook.GetSecret())
		key, err := sent.DeployKey("p", shop)
		require.NoError(t, err)
		require.Equal(t, "key", key)
		hook, err = sent.HookSecret("p", code)
		require.NoError(t, err)
		require.Equal(t, []byte("code-hook"), hook.GetSecret())
		_, err = sent.DeployKey("p", code)
		require.ErrorIs(t, err, client.ErrNoCredentials, "a hook secret kept is no deploy key")
		_, err = sent.HookSecret("q", "GitHub.com/Acme/Shop")
		require.ErrorIs(t, err, client.ErrNoCredentials)
	}, func(intact bool) {
		recorded(t, intact, l.HookSecretsAsked()[asked:], []Ask{{"p", shop}, {"p", code}, {"q", "GitHub.com/Acme/Shop"}})
	})

	l.FailOn(AskHookSecret, connect.NewError(connect.CodeUnavailable, errors.New("down")))
	_, err := links.HookSecret(ctx, "p", shop)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	key, err := sent.DeployKey("p", shop)
	require.NoError(t, err, "a refused hook secret refuses no deploy key")
	require.Equal(t, "key", key)
	l.FailOn(AskDeployKey, errors.New("down"))
	_, err = sent.DeployKey("p", shop)
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err), "an error that is no connect error is internal")
	l.FailOn(AskHookSecret, nil)
	l.FailOn(AskDeployKey, nil)
	_, err = sent.HookSecret("p", shop)
	require.NoError(t, err)
	_, err = sent.DeployKey("p", shop)
	require.NoError(t, err)
}

// The mock answers links as auth does: a project's main repository first, a link
// proven or pending, unlinked, proven and its key's read recorded; a user's role and
// a project's names; and a NotFound for any there is none of. Every ask is recorded.
func TestTheMockAnswersLinksRolesAndNamesAsAuthDoes(t *testing.T) {
	l := NewLinks()
	l.Link("p", shop, code)
	l.Link("p", "github.com/acme/extra")
	l.Pending("q", "GitHub.com/Acme/Shop")
	l.Grant("p", "u1", orgs.Admin)
	l.Name("p", "acme", "shop")
	c, at := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })
	sent := sending{t, links}

	repos := func(ls []*authv1.RepositoryLink) []string {
		var out []string
		for _, k := range ls {
			out = append(out, k.GetProject()+" "+k.GetRepository())
		}
		return out
	}
	var asked int
	at.intact(func() {
		asked = len(l.Asks())
		ls, err := sent.Linked("p", "")
		require.NoError(t, err)
		require.Equal(t, []string{"p " + shop, "p " + code, "p github.com/acme/extra"}, repos(ls))
		require.True(t, ls[0].GetMain())
		require.False(t, ls[2].GetMain(), "a project linked again keeps its main repository")
		require.NotZero(t, ls[0].GetProvenUnix())
		ls, err = sent.Linked("", shop)
		require.NoError(t, err)
		require.Equal(t, []string{"p " + shop, "q " + shop}, repos(ls))
		require.True(t, ls[1].GetMain())
		require.Zero(t, ls[1].GetProvenUnix(), "a pending link is not proven")
		ls, err = sent.Linked("", "")
		require.NoError(t, err)
		require.Len(t, ls, 4)
	}, func(intact bool) {
		recorded(t, intact, l.Asked()[asked:], []string{"", shop, ""})
		recorded(t, intact, l.Asks()[asked:], []Ask{{"p", ""}, {"", shop}, {"", ""}})
	})

	require.False(t, l.Proven("q", shop))
	require.NoError(t, sent.Prove("q", shop))
	require.True(t, l.Proven("q", shop))
	require.NoError(t, sent.Prove("q", shop), "a proven link proves again")
	require.True(t, l.Proven("q", shop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.Prove("q", code)))
	require.False(t, l.Proven("q", code))

	var reads int
	at.intact(func() {
		reads = len(l.KeyReads())
		require.NoError(t, sent.KeyRead("p", shop, true))
		require.True(t, l.KeyRefused("p", shop))
		require.NoError(t, sent.KeyRead("p", shop, true))
		require.True(t, l.KeyRefused("p", shop))
		require.NoError(t, sent.KeyRead("p", shop, false))
		require.False(t, l.KeyRefused("p", shop))
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.KeyRead("q", code, true)))
		require.False(t, l.KeyRefused("q", code))
	}, func(intact bool) {
		recorded(t, intact, l.KeyReads()[reads:], []bool{true, true, false, true})
	})

	var roles int
	at.intact(func() {
		roles = len(l.RolesAsked())
		role, err := sent.Role("p", "u1")
		require.NoError(t, err)
		require.Equal(t, client.Admin, role)
		_, err = sent.Role("p", "u2")
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	}, func(intact bool) {
		recorded(t, intact, l.RolesAsked()[roles:], []string{"p u1", "p u2"})
	})

	org, name, err := sent.Named("p")
	require.NoError(t, err)
	require.Equal(t, [2]string{"acme", "shop"}, [2]string{org, name})
	_, _, err = sent.Named("q")
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	l.Unlink("p", "GitHub.com/Acme/Shop-Code")
	ls, err := sent.Linked("p", "")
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
		require.NoError(t, rpctest.Sent(t, ask), "call %d answers again", call)
	}

	l.Fail(down)
	for call, ask := range calls {
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(ask()), "call %d refused with every other", call)
	}
	l.Fail(nil)
	for call, ask := range calls {
		require.NoError(t, rpctest.Sent(t, ask), "call %d answers again", call)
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
	sent := sending{t, links}

	ls, err := sent.Linked("q", "")
	require.NoError(t, err)
	require.Empty(t, ls, "a relink of no link makes none")
	ls, err = sent.Linked("p", "")
	require.NoError(t, err)
	require.Len(t, ls, 1)
	require.Equal(t, "r1", ls[0].GetRelink())
	down := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	before := len(l.HookSecretsAsked())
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
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(sent.ProveRelink("p", code, "r1")), "no link, no relink")
	asked := l.HookSecretsAsked()[before:]
	require.NotEmpty(t, asked, "a relink's hook secret asked is an ask of a hook secret")
	for _, a := range asked {
		require.Equal(t, Ask{"p", shop}, a, "a relink's hook secret is asked of its link, asked again only as a read answered Unavailable is")
	}

	require.NoError(t, sent.ProveRelink("p", shop, "r1"))
	require.False(t, l.KeyRefused("p", shop))
	hook, err := sent.HookSecret("p", shop)
	require.NoError(t, err)
	require.Equal(t, [2]string{"hook-2", "hook"}, [2]string{string(hook.GetSecret()), string(hook.GetPrevious())})
	key, err := sent.DeployKey("p", shop)
	require.NoError(t, err)
	require.Equal(t, "key-2", key)

	l.Relink("p", shop, "r2", []byte("hook-3"), "key-3")
	l.Unlink("p", shop)
	l.Link("p", shop)
	_, err = sent.RelinkHookSecret("p", shop, "r2")
	require.ErrorIs(t, err, client.ErrNoCredentials, "the unlink left the relink")
}

// An ask held by a gate runs once it is released, seeing what happened meanwhile: a
// link unlinked while its proof was in flight answers NotFound.
func TestAHeldAskSeesWhatHappenedWhileItWasHeld(t *testing.T) {
	l := NewLinks()
	l.Link("p", shop)
	c, _ := served(t, l, nil)
	links := c.Links()
	t.Cleanup(func() { links.Close() })
	sent := sending{t, links}

	gate := l.Hold()
	proved := make(chan error, 1)
	go func() { proved <- sent.Prove("p", shop) }()
	<-gate.Entered()
	l.Unlink("p", shop)
	gate.Release()
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(<-proved))
	require.Equal(t, []string{shop}, l.Asked(), "a proof sent again found the link gone and asked nothing")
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
	remote, err := c.At(at.auth)
	require.NoError(t, err)
	t.Cleanup(remote.Close)

	var asked int
	at.intact(func() {
		asked = ids.Asked()
		user, err := rpctest.Again(t, func() (string, error) { return callers.Caller(ctx, "tok") })
		require.NoError(t, err)
		require.Equal(t, "u1", user)
		_, err = rpctest.Again(t, func() (string, error) { return callers.Caller(ctx, "bad") })
		require.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
		ids.Fail(errors.New("down"))
		_, err = rpctest.Again(t, func() (string, error) { return callers.Caller(ctx, "tok") })
		require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
		ids.Fail(nil)

		user, err = rpctest.Again(t, func() (string, error) { return remote.Caller(ctx, "tok") })
		require.NoError(t, err)
		require.Equal(t, "u1", user)
	}, func(intact bool) {
		if intact {
			require.Equal(t, 4, ids.Asked()-asked)
			return
		}
		require.GreaterOrEqual(t, ids.Asked()-asked, 4, "each call answered was asked")
	})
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
