package builder

import (
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/git/gittest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	authService "github.com/taubyte/tau/services/auth"
	authmock "github.com/taubyte/tau/services/auth/mock"
	builderclient "github.com/taubyte/tau/services/builder/client"
	"github.com/taubyte/tau/services/forge/client/drivers"
)

// instance is a node on mn connected to others, its builder section written as
// section.
func instance(t *testing.T, mn *peer.Mocknet, section map[string]any, others ...*servicetest.Instance) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, mn, others...)
	in.Configure(builderclient.Descriptor.Name, func(into any) error {
		raw, err := yaml.Marshal(section)
		if err != nil {
			return err
		}
		return yaml.Unmarshal(raw, into)
	})
	return in
}

// lone is a node on mn alone, as its builder is made on it.
func lone(t *testing.T, mn *peer.Mocknet, section map[string]any) service.Host {
	t.Helper()
	return instance(t, mn, section).For(t, builderclient.Descriptor.Name)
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

func TestABuilderReadsAPrivateRepositoryWithTheDeployKeyALinkStored(t *testing.T) {
	// No agent: a clone must authenticate with the link's key or not at all.
	t.Setenv("SSH_AUTH_SOCK", "")

	deployKey, public := gittest.KeyPair(t)
	host := gittest.NewServer(t, public)
	st, commit := gittest.Repository(t, map[string]string{"project.yaml": "name: private\nenvironments:\n  prod:\n    branches: [\"*\"]\n"})
	host.Serve("/acme/private.git", st)
	repository := host.Addr + "/acme/private"

	kept := authmock.NewLinks()
	kept.Link("private", repository)
	mn := peertest.Net(t)
	auth := servicetest.New(t, mn)
	auth.Start(t, service.Auth, kept.On(auth.For(t, service.Auth)))
	in := instance(t, mn, nil, auth)
	require.Eventually(t, func() bool { return len(in.Find(authService.Protocol).Known()) > 0 }, 10*time.Second, 10*time.Millisecond)
	r, err := Open(in.For(t, builderclient.Descriptor.Name), Config{
		Domains: Domains{Trusted: true},
		Forges: []drivers.Forge{{
			Host: host.Addr, Driver: drivers.GitHub,
			HostKeys: []string{strings.TrimSpace(string(gossh.MarshalAuthorizedKey(host.HostKey)))},
		}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { r.Close() })
	exec := r.exec
	plan := func(commit string) ([]string, error) {
		return exec.Plan(t.Context(), builderclient.Work{JobID: "j", RepositoryKey: repository, Ref: "refs/heads/main", CommitSHA: commit, ProjectID: "private", Configures: true}, io.Discard)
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
