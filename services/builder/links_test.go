package builder

import (
	"errors"
	"reflect"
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

// mainOf and keyOf ask auth as a run does, sending again what the contract says to.
func mainOf(t *testing.T, l links, project string) (string, error) {
	return rpctest.Again(t, func() (string, error) { return l.MainRepository(t.Context(), project) })
}

func keyOf(t *testing.T, l links, project, repository string) (string, error) {
	return rpctest.Again(t, func() (string, error) { return l.DeployKey(t.Context(), project, repository) })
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

	main, err := mainOf(t, l, linkedID)
	require.NoError(t, err)
	require.Equal(t, linkedCfg, main)
	main, err = mainOf(t, l, "many")
	require.NoError(t, err)
	require.Equal(t, "github.com/acme/many-config", main, "several code repositories, unsorted: still the configuration")

	for _, project := range []string{"headless", "nobody"} {
		_, err = mainOf(t, l, project)
		require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "%s has no proven main repository", project)
	}

	kept.Fail(errors.New("auth is not reachable"))
	_, err = l.MainRepository(t.Context(), linkedID)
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

	key, err := keyOf(t, l, linkedID, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "none kept clones with none: a public repository")

	kept.KeepDeployKey(linkedID, linkedCode, "-----BEGIN OPENSSH PRIVATE KEY-----")
	key, err = keyOf(t, l, linkedID, linkedCode)
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----", key)
	key, err = keyOf(t, l, other, linkedCode)
	require.NoError(t, err)
	require.Empty(t, key, "the second project kept no key, so it is not handed the first's")

	kept.Fail(errors.New("auth is not reachable"))
	_, err = l.DeployKey(t.Context(), linkedID, linkedCode)
	require.Error(t, err)
}

// A RUN CANNOT READ A LINK'S HOOK SECRET, which is forge's: what it reads auth's links
// through asks for a project's links and a deploy key and nothing else, and auth is
// asked for no hook secret when the deploy key is read.
func TestARunCannotReadAHookSecret(t *testing.T) {
	var asks []string
	for m := range reflect.TypeFor[linked]().Methods() {
		asks = append(asks, m.Name)
	}
	require.Equal(t, []string{"DeployKey", "Linked"}, asks)

	kept := authmock.NewLinks()
	kept.Link(linkedID, linkedCfg)
	kept.KeepHookSecret(linkedID, linkedCfg, &authv1.LinkHookSecret{Secret: []byte("forge's alone")})
	kept.KeepDeployKey(linkedID, linkedCfg, "-----BEGIN OPENSSH PRIVATE KEY-----")
	l := linkedTo(t, kept)
	key, err := keyOf(t, l, linkedID, linkedCfg)
	require.NoError(t, err)
	require.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----", key)
	require.Empty(t, kept.HookSecretsAsked(), "a run asked auth for a hook secret")
}
