package builder

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/git/gittest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/forge/client/drivers"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/plm/linked"
	"github.com/taubyte/tau/services/plm/run"
	"github.com/taubyte/tau/services/vault"
)

// node is an instance as a builder sees it: a peer, what runs beside it, and the
// section an operator wrote.
type node struct {
	peer.Node
	*service.Served
	running []service.Running
	section map[string]any
}

func (n *node) Peer() peer.Node            { return n.Node }
func (n *node) Running() []service.Running { return n.running }
func (*node) Root() string                 { return "" }
func (*node) Cloud() string                { return "test" }
func (*node) Region() string               { return "" }
func (*node) Now() time.Time               { return time.Now() }

func (n *node) Config(into any) error {
	raw, err := yaml.Marshal(n.section)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

func lone(t *testing.T, mn *peer.Mocknet, section map[string]any) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	return &node{Node: p, Served: service.NewServed(p.Host(), nil, rpc.Retry{For: 50 * time.Millisecond}), section: section}
}

func TestABuilderRefusesWhatItCannotBuildWith(t *testing.T) {
	for name, section := range map[string]map[string]any{
		"a daemon nothing opens":        {"container": map[string]any{"backend": "podman"}},
		"a forge with no driver":        {"forges": []any{map[string]any{"host": "code.example.com", "driver": "fossil"}}},
		"a host key that is junk":       {"forges": []any{map[string]any{"host": "git.example.com", "driver": "gitea", "hostkeys": []any{"junk"}}}},
		"a section of the wrong shape":  {"mirror": map[string]any{"many": "places"}},
		"a mirror that is not a url":    {"mirror": "somewhere"},
		"a mirror that is not a folder": {"mirror": "https://mirror.example.com"},
		"uploads it cannot keep":        {"uploads": "/dev/null/uploads"},
	} {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			_, err := New(lone(t, mn, section))
			require.Error(t, err, "the builder makes its parts as it is made, and refuses there")
		})
	}
	_, err := containers.Open(containers.Declared{Backend: "podman"})
	require.ErrorIs(t, err, containers.ErrUnknownBackend)
}

func TestAnUntrustedCloudProvesZonesThroughCM(t *testing.T) {
	mn := peertest.Net(t)
	h := lone(t, mn, nil)
	d, err := provers(h, Config{})
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	require.Error(t, d.Prove(t.Context(), "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192", "example.com"), "no cm anywhere proves nothing")

	trust, err := provers(h, Config{Domains: Domains{Trusted: true}})
	require.NoError(t, err)
	require.NoError(t, trust.Prove(t.Context(), "anything", "example.com"))
	require.NoError(t, trust.Close())
}

// noSecrets is a vault holding no project's secret.
type noSecrets struct{}

func (noSecrets) Secret(context.Context, string, string, string) (string, error) {
	return "", vault.ErrNotSet
}

func TestABuilderReadsAPrivateRepositoryWithTheDeployKeyALinkStored(t *testing.T) {
	// No agent: a clone must authenticate with the link's key or not at all.
	t.Setenv("SSH_AUTH_SOCK", "")

	deployKey, public := gittest.KeyPair(t)
	host := gittest.NewServer(t, public)
	st, commit := gittest.Repository(t, map[string]string{"project.yaml": "name: private\nenvironments:\n  prod:\n    branches: [\"*\"]\n"})
	host.Serve("/acme/private.git", st)
	repository := host.Addr + "/acme/private"

	reg, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	require.NoError(t, err)
	table := func(context.Context) (manifests.Table, error) { return reg, nil }
	kept := authmock.NewLinks()
	kept.Link("private", repository)
	cfg := Config{Forges: []drivers.Forge{{
		Host: host.Addr, Driver: drivers.GitHub,
		HostKeys: []string{strings.TrimSpace(string(gossh.MarshalAuthorizedKey(host.HostKey)))},
	}}}
	exec, err := compose("", cfg, linked.Credentials{Projects: linked.Projects{Links: kept}}, table, noSecrets{}, trusted{})
	require.NoError(t, err)
	plan := func(commit string) ([]string, error) {
		return exec.Plan(t.Context(), run.Work{JobID: "j", RepositoryKey: repository, Ref: "refs/heads/main", CommitSHA: commit, ProjectID: "private"}, io.Discard)
	}

	// Nothing stored: read with no key, and refused.
	_, err = plan(commit)
	require.Error(t, err, "a private repository with no deploy key stored is not readable")

	// Another key stored under the name: refused by the host.
	stranger, _ := gittest.KeyPair(t)
	kept.Keep("private", repository, &authv1.LinkCredentials{DeployKey: stranger})
	_, err = plan(commit)
	require.Error(t, err, "a key the host does not admit reads nothing")

	// The link's key: the commit is cloned from the forge and planned.
	kept.Keep("private", repository, &authv1.LinkCredentials{DeployKey: deployKey})
	environments, err := plan(commit)
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, environments)
	_, err = plan(strings.Repeat("0", 40))
	require.Error(t, err, "a commit the repository does not hold is not planned")
}

func TestADevelopmentCloudsBuilderReadsItsMirrorAndUploads(t *testing.T) {
	mn := peertest.Net(t)
	uploads := t.TempDir() + "/uploads"
	h := lone(t, mn, map[string]any{
		"uploads": uploads,
		"mirror":  "file://" + t.TempDir(),
		"domains": map[string]any{"trusted": true},
	})
	r, err := New(h)
	require.NoError(t, err)
	require.NoError(t, r.Start(t.Context()))
	t.Cleanup(func() { r.Close() })
	require.DirExists(t, uploads, "the uploads directory is the build's to make")
}

func TestACodeBuildReadsTheRegistersTable(t *testing.T) {
	reg, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	require.NoError(t, err)
	r := tableReader{table: func(context.Context) (manifests.Table, error) { return reg, nil }}

	envs, err := r.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, envs)
	_, err = reg.Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1,
		Compiled: []byte(`{"object":{"id":"f7b64be8-ca2e-8dbd-8dcd-63a2e62fc1c6","name":"shop"}}`)})
	require.NoError(t, err)
	pointer, err := r.Resolve(t.Context(), "shop", "prod")
	require.NoError(t, err)
	compiled, err := r.Object(t.Context(), pointer.Object)
	require.NoError(t, err)
	require.Contains(t, string(compiled), "shop")

	gone := errors.New("no manifests node is reachable")
	none := tableReader{table: func(context.Context) (manifests.Table, error) { return nil, gone }}
	_, err = none.Environments(t.Context(), "shop")
	require.ErrorIs(t, err, gone)
	_, err = none.Resolve(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, gone)
	_, err = none.Object(t.Context(), "id")
	require.ErrorIs(t, err, gone)
}
