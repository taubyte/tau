package auth

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/orgs"
)

// told is what the cloud's services are told of a project's links, through the client
// they read auth with: which links there are and what they say, proving one, a
// deploy key found refused, a user's role, and a link's credentials, each with what
// is not found; then a relink, which relink makes and names, read and proven.
func told(t *testing.T, l *authclient.Links, project string, relink func() string) []string {
	t.Helper()
	ctx := t.Context()
	var out []string
	say := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }
	linked := func(project, repository string) ([]*authv1.RepositoryLink, error) {
		return rpctest.Again(t, func() ([]*authv1.RepositoryLink, error) { return l.Linked(ctx, project, repository) })
	}
	hookSecret := func(project, repository, relink string) (*authv1.LinkHookSecret, error) {
		return rpctest.Again(t, func() (*authv1.LinkHookSecret, error) {
			if relink != "" {
				return l.RelinkHookSecret(ctx, project, repository, relink)
			}
			return l.HookSecret(ctx, project, repository)
		})
	}
	deployKey := func(project, repository, relink string) (string, error) {
		return rpctest.Again(t, func() (string, error) {
			if relink != "" {
				return l.RelinkDeployKey(ctx, project, repository, relink)
			}
			return l.DeployKey(ctx, project, repository)
		})
	}
	prove := func(repository, relink string) error {
		return rpctest.Sent(t, func() error {
			if relink != "" {
				return l.ProveRelink(ctx, project, repository, relink)
			}
			return l.Prove(ctx, project, repository)
		})
	}
	keyRead := func(repository string) error {
		return rpctest.Sent(t, func() error { return l.KeyRead(ctx, project, repository, true) })
	}
	role := func(user string) (authclient.Role, error) {
		return rpctest.Again(t, func() (authclient.Role, error) { return l.Role(ctx, project, user) })
	}
	links := func(project, repository string) {
		ls, err := linked(project, repository)
		require.NoError(t, err)
		for _, k := range ls {
			say("link %s main=%v proven=%v refused=%v", k.GetRepository(), k.GetMain(), k.GetProvenUnix() != 0, k.GetKeyRefusedUnix() != 0)
		}
	}
	links(project, "")
	require.NoError(t, prove("GitHub.com/Acme/Shop", ""))
	links("", shopRepo)
	say("prove other: %s", connect.CodeOf(prove("github.com/acme/other", "")))
	require.NoError(t, keyRead(shopRepo))
	links(project, shopRepo)
	say("key read other: %s", connect.CodeOf(keyRead("github.com/acme/other")))
	r, err := role("u1")
	require.NoError(t, err)
	say("role u1: %s", r)
	_, err = role("u2")
	say("role u2: %s", connect.CodeOf(err))
	hook, err := hookSecret(project, "GitHub.com/Acme/Shop", "")
	require.NoError(t, err)
	say("hook secret %s previous=%q", hook.GetSecret(), hook.GetPrevious())
	key, err := deployKey(project, "GitHub.com/Acme/Shop", "")
	require.NoError(t, err)
	say("deploy key %s", key)
	_, err = hookSecret(project, "github.com/acme/other", "")
	say("hook secret of other: %v", errors.Is(err, ErrNoCredentials))
	_, err = deployKey(project, "github.com/acme/other", "")
	say("deploy key of other: %v", errors.Is(err, ErrNoCredentials))

	id := relink()
	ls, err := linked(project, shopRepo)
	require.NoError(t, err)
	say("relink waits: %v", ls[0].GetRelink() == id)
	hook, err = hookSecret(project, shopRepo, "")
	require.NoError(t, err)
	say("hook secret while relinking %s", hook.GetSecret())
	hook, err = hookSecret(project, shopRepo, id)
	require.NoError(t, err)
	say("relink hook secret %s", hook.GetSecret())
	key, err = deployKey(project, "GitHub.com/Acme/Shop", id)
	require.NoError(t, err)
	say("relink deploy key %s", key)
	_, err = hookSecret(project, shopRepo, "other")
	say("hook secret of another relink: %v", errors.Is(err, ErrNoCredentials))
	_, err = deployKey(project, shopRepo, "other")
	say("deploy key of another relink: %v", errors.Is(err, ErrNoCredentials))
	say("prove another relink: %s", connect.CodeOf(prove(shopRepo, "other")))
	require.NoError(t, prove(shopRepo, id))
	require.NoError(t, prove(shopRepo, id), "a relink proven proves again as nothing")
	links(project, shopRepo)
	ls, err = linked(project, shopRepo)
	require.NoError(t, err)
	say("relinked: serving=%v waiting=%q", ls[0].GetCredentials() == id, ls[0].GetRelink())
	hook, err = hookSecret(project, shopRepo, "")
	require.NoError(t, err)
	say("hook secret %s previous=%q replaced=%v", hook.GetSecret(), hook.GetPrevious(), hook.GetReplacedAt() != 0)
	key, err = deployKey(project, shopRepo, "")
	require.NoError(t, err)
	say("deploy key %s", key)
	return out
}

// The links mock tells the cloud's services what auth does, so a test reading links
// through it reads what auth would answer.
func TestTheLinksMockAnswersAsAuthDoes(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, err := f.s.orgs.CreateOrg(ctx, "u1", "acme")
	require.NoError(t, err)
	p, err := f.s.orgs.CreateProject(ctx, "u1", "acme", "", "shop")
	require.NoError(t, err)
	_, err = rpctest.Again(t, func() (orgs.Link, error) {
		return f.s.orgs.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook"), "deploy")
	})
	require.NoError(t, err)
	real := authclient.New(f.n).Links()
	t.Cleanup(func() { real.Close() })
	want := told(t, real, p.ID, func() string {
		l, err := rpctest.Again(t, func() (orgs.Link, error) {
			return f.s.orgs.LinkRepository(ctx, "u1", p.ID, shopRepo, []byte("hook-2"), "deploy-2")
		})
		require.NoError(t, err)
		return l.Relink
	})

	mock := authmock.NewLinks()
	mock.Pending(p.ID, shopRepo)
	mock.Grant(p.ID, "u1", orgs.Owner)
	mock.KeepHookSecret(p.ID, shopRepo, &authv1.LinkHookSecret{Secret: []byte("hook")})
	mock.KeepDeployKey(p.ID, shopRepo, "deploy")
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.Auth, mock.On(node.For(t, service.Auth)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	mocked := authclient.New(reader).Links()
	t.Cleanup(func() { mocked.Close() })

	require.Equal(t, want, told(t, mocked, p.ID, func() string {
		mock.Relink(p.ID, shopRepo, "r1", []byte("hook-2"), "deploy-2")
		return "r1"
	}))
}

// The links mock refuses as auth does when it cannot answer, and holds an ask a test
// gates.
func TestTheLinksMockFailsAndHolds(t *testing.T) {
	mock := authmock.NewLinks()
	mock.Link("QmShop", shopRepo)
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.Auth, mock.On(node.For(t, service.Auth)))
	reader := servicetest.New(t, mn, node)
	servicetest.Finds(t, reader, Protocol, node.ID())
	l := authclient.New(reader).Links()
	t.Cleanup(func() { l.Close() })

	linked := func(project string) ([]*authv1.RepositoryLink, error) {
		return rpctest.Again(t, func() ([]*authv1.RepositoryLink, error) { return l.Linked(t.Context(), project, shopRepo) })
	}

	// What the mock records is checked exactly on a run the network carried intact.
	intact := func(step func(), check func(intact bool)) {
		for {
			faulted := mn.Faulted(reader.ID(), node.ID())
			step()
			ok := mn.Faulted(reader.ID(), node.ID()) == faulted
			check(ok)
			if ok {
				return
			}
		}
	}
	var asked int
	intact(func() {
		asked = len(mock.Asks())
		gate := mock.Hold()
		done := make(chan error, 1)
		go func() {
			_, err := rpctest.Again(t, func() ([]*authv1.RepositoryLink, error) { return l.Linked(context.Background(), "", shopRepo) })
			done <- err
		}()
		<-gate.Entered()
		gate.Release()
		require.NoError(t, <-done)
	}, func(intact bool) {
		asks := mock.Asks()[asked:]
		if intact {
			require.Equal(t, []string{shopRepo}, mock.Asked()[asked:])
			require.Equal(t, []authmock.Ask{{Repository: shopRepo}}, asks)
			return
		}
		require.NotEmpty(t, asks)
		for _, a := range asks {
			require.Equal(t, authmock.Ask{Repository: shopRepo}, a, "an ask the test did not make")
		}
	})

	mock.Unlink("QmShop", shopRepo)
	ls, err := linked("")
	require.NoError(t, err)
	require.Empty(t, ls)

	mock.Fail(connect.NewError(connect.CodePermissionDenied, errors.New("no")))
	_, err = linked("")
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "a refusal auth names crosses as it was named")
	mock.Fail(errors.New("broken"))
	_, err = linked("")
	require.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	mock.Fail(nil)

	// ONE CALL FAILS ALONE, the others answering.
	mock.Link("QmShop", shopRepo)
	var reads int
	intact(func() {
		reads = len(mock.KeyReads())
		for call, ask := range map[authmock.Call]func() error{
			authmock.AskHookSecret: func() error { _, err := l.HookSecret(t.Context(), "QmShop", shopRepo); return err },
			authmock.AskDeployKey:  func() error { _, err := l.DeployKey(t.Context(), "QmShop", shopRepo); return err },
			authmock.AskRole:       func() error { _, err := l.Role(t.Context(), "QmShop", "u1"); return err },
			authmock.AskProve:      func() error { return l.Prove(t.Context(), "QmShop", shopRepo) },
			authmock.AskKeyRead:    func() error { return l.KeyRead(t.Context(), "QmShop", shopRepo, true) },
		} {
			mock.FailOn(call, connect.NewError(connect.CodeUnavailable, errors.New("down")))
			require.Equal(t, connect.CodeUnavailable, connect.CodeOf(ask()), "call %d", call)
			ls, err := rpctest.Again(t, func() ([]*authv1.RepositoryLink, error) { return l.Linked(t.Context(), "QmShop", "") })
			require.NoError(t, err)
			require.Len(t, ls, 1)
			mock.FailOn(call, nil)
		}
		require.NoError(t, rpctest.Sent(t, func() error { return l.KeyRead(t.Context(), "QmShop", shopRepo, false) }))
	}, func(intact bool) {
		got := mock.KeyReads()[reads:]
		if intact {
			require.Equal(t, []bool{true, false}, got)
			return
		}
		require.False(t, got[len(got)-1], "the key read last answered was not the last recorded")
	})
}
