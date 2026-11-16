package plm

import (
	"context"
	"errors"
	"testing"
	"time"

	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/plm/linked"

	"github.com/stretchr/testify/require"

	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/plm/ingress"
)

const (
	linkedID   = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
	linkedCfg  = "github.com/acme/config"
	linkedCode = "github.com/acme/code"
)

func linkedLinks() *authmock.Links {
	l := authmock.NewLinks()
	l.Link(linkedID, linkedCfg, linkedCode)
	return l
}

// unreadable is links whose credentials cannot be read.
type unreadable struct{ *authmock.Links }

func (unreadable) Of(context.Context, string, string) (*authv1.LinkCredentials, error) {
	return nil, errors.New("auth unreachable")
}

func TestAHookIsTheLinkAndItsSecret(t *testing.T) {
	links := linkedLinks()
	ctx := t.Context()

	l := hooks{linked.Credentials{Projects: linked.Projects{Links: links}}}

	_, err := l.Hook(ctx, linkedID)
	require.ErrorIs(t, err, ingress.ErrNoHook, "linked with no secret kept is not a hook")
	_, err = l.Hook(ctx, "nobody")
	require.ErrorIs(t, err, ingress.ErrNoHook)

	// EACH REPOSITORY HAS ITS OWN SECRET, and one with none is left out.
	links.Keep(linkedID, linkedCode, &authv1.LinkCredentials{HookSecret: []byte("code-secret")})
	hook, err := l.Hook(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, ingress.Hook{Project: linkedID, Repositories: []ingress.HookRepository{{Key: linkedCode, Secret: []byte("code-secret")}}}, hook)

	links.Keep(linkedID, linkedCfg, &authv1.LinkCredentials{HookSecret: []byte("cfg-secret")})
	hook, err = l.Hook(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, ingress.Hook{Project: linkedID, Repositories: []ingress.HookRepository{
		{Key: linkedCfg, Secret: []byte("cfg-secret")}, {Key: linkedCode, Secret: []byte("code-secret")},
	}}, hook)

	_, err = hooks{linked.Credentials{Projects: linked.Projects{Links: unreadable{links}}}}.Hook(ctx, linkedID)
	require.Error(t, err)
	require.NotErrorIs(t, err, ingress.ErrNoHook, "an unreachable auth is not an answer")

	_, err = hooks{linked.Credentials{}}.Hook(ctx, linkedID)
	require.ErrorIs(t, err, linked.ErrNoLinks)
}

func TestAHookCarriesTheSecretItsSecretReplaced(t *testing.T) {
	at := time.Unix(1700000000, 0)
	links := linkedLinks()
	links.Keep(linkedID, linkedCode, &authv1.LinkCredentials{HookSecret: []byte("new"), PreviousHookSecret: []byte("old"), ReplacedAt: at.UnixNano()})
	links.Keep(linkedID, linkedCfg, &authv1.LinkCredentials{HookSecret: []byte("cfg-secret")})
	hook, err := hooks{linked.Credentials{Projects: linked.Projects{Links: links}}}.Hook(t.Context(), linkedID)
	require.NoError(t, err)
	require.Equal(t, []ingress.HookRepository{
		{Key: linkedCfg, Secret: []byte("cfg-secret")},
		{Key: linkedCode, Secret: []byte("new"), Previous: []byte("old"), Replaced: at},
	}, hook.Repositories)
}

func TestWhatIsPublishedIsReadBackFromTheRegister(t *testing.T) {
	r, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	require.NoError(t, err)
	p := published{table: func(context.Context) (manifests.Table, error) { return r, nil }}

	// A project nobody published has no deployments, and asking is not an error.
	got, err := p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, got)

	compiled := []byte(`{"object":{"id":"QmXnnyufdzAWL5CqZ2RnSNgPbvCc1ALT73s6epPrRnZ1Zd","name":"shop"}}`)
	_, err = r.Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)

	got, err = p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, got)
	read, err := p.Compiled(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.JSONEq(t, string(compiled), string(read))
	_, err = p.Compiled(t.Context(), "shop", "preview")
	require.Error(t, err)

	// With no manifests to ask, it fails rather than answering nothing.
	gone := errors.New("no register is reachable")
	none := published{table: func(context.Context) (manifests.Table, error) { return nil, gone }}
	_, err = none.Environments(t.Context(), "shop")
	require.ErrorIs(t, err, gone)
	_, err = none.Compiled(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, gone)
}
