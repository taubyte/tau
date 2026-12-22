package builder

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
)

const (
	linkedID   = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
	linkedCfg  = "github.com/acme/config"
	linkedCode = "github.com/acme/code"
)

// linkedTo is a run's links, read from kept served as auth on the network.
func linkedTo(t *testing.T, kept *authmock.Links) links {
	t.Helper()
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	auth.Start(t, service.Auth, kept.On(auth.For(t, service.Auth)))
	in := servicetest.New(t, mn, auth)
	servicetest.Finds(t, in, authclient.Protocol, auth.ID())
	l := authclient.New(in).Links()
	t.Cleanup(func() { l.Close() })
	return links{auth: l}
}

// A BARE PATH IS BUILT FROM THE CONFIGURATION REPOSITORY, never a code one, and only
// once forge proved its link.
func TestABarePathIsBuiltFromTheProvenMainRepository(t *testing.T) {
	kept := authmock.NewLinks()
	kept.Link(linkedID, linkedCfg, linkedCode)
	kept.Link("many", "github.com/acme/many-config", "github.com/acme/zeta", "github.com/acme/alpha", "github.com/acme/mid")
	kept.Pending("headless", "github.com/acme/headless")
	kept.Link("headless", "github.com/acme/headless-code")
	l := linkedTo(t, kept)
	ctx := t.Context()

	main, err := l.MainRepository(ctx, linkedID)
	require.NoError(t, err)
	require.Equal(t, linkedCfg, main)
	main, err = l.MainRepository(ctx, "many")
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/many-config", main, "several code repositories, unsorted: still the configuration")

	for _, project := range []string{"headless", "nobody"} {
		_, err = l.MainRepository(ctx, project)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%s has no proven main repository", project)
	}

	kept.Fail(errors.New("auth is not reachable"))
	_, err = l.MainRepository(ctx, linkedID)
	require.Error(t, err)
}

// A CLONE USES THE DEPLOY KEY ITS PROJECT'S LINK KEPT, none when it kept none, and
// never another project's on the same repository.
func TestAClonesDeployKeyIsItsOwnProjects(t *testing.T) {
	kept := authmock.NewLinks()
	kept.Link(linkedID, linkedCfg, linkedCode)
	const other = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081ff"
	kept.Link(other, "github.com/acme/other-config", linkedCode)
	l := linkedTo(t, kept)
	ctx := t.Context()

	key, err := l.DeployKey(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "none kept clones with none: a public repository")

	kept.Keep(linkedID, linkedCode, &authv1.LinkCredentials{DeployKey: "-----BEGIN OPENSSH PRIVATE KEY-----"})
	key, err = l.DeployKey(ctx, linkedID, linkedCode)
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----", key)
	key, err = l.DeployKey(ctx, other, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "the second project kept no key, so it is not handed the first's")

	kept.Fail(errors.New("auth is not reachable"))
	_, err = l.DeployKey(ctx, linkedID, linkedCode)
	require.Error(t, err)
}
