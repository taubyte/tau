package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

// What is asserted is what the seam was asked, never what the fake answered: the
// harness's stand-in concocts a registry reference, so the arguments (which artifact,
// asked at all) are the behaviour.

type asked struct {
	id registry.Identity

	answer string
	err    error
	calls  int
}

func (a *asked) Artifact(_ context.Context, id registry.Identity) (string, error) {
	a.calls++
	a.id = id
	if a.err != nil {
		return "", a.err
	}
	return a.answer, nil
}

// resolving is a Service with nothing but the seam, which is all artifactOf
// reads. A nil seam is a node that resolves no artifacts.
func resolving(seam Artifacts) *Service {
	s := &Service{}
	if seam != nil {
		s.artifacts = seam
	}
	return s
}

// aWorkload is the resource naming the package. Its own id and kind are never what
// the seam is asked about: what it runs is the package's artifact.
var aWorkload = Target{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"}

const thePackage = "QmThePackagesOwnResourceID"

// pinned is a revision pinning the package at a commit.
var pinned = manifests.Pointer{Builds: map[string]string{thePackage: "c0ffee", "QmAnother": "decaf"}}

func runs(kind, field, value string) ranPackage {
	src := specs.PackageSource{Kind: kind}
	switch field {
	case "image":
		src.Image = value
	case "builtin":
		src.Builtin = value
	case "git":
		src.Git = value
	}
	return ranPackage{Package: specs.Package{Name: "paylib", Source: src}, ID: thePackage}
}

func TestArtifactOf(t *testing.T) {
	type testCase struct {
		name    string
		pkg     ranPackage
		seam    *asked
		pointer manifests.Pointer

		artifact string
		kept     bool   // read from the registry rather than resolved by the tier
		err      error  // errors.Is
		says     string // substring of the refusal
		asks     registry.Identity
	}
	built := registry.Identity{Project: "shop", Environment: "prod", Resource: thePackage, Commit: "c0ffee"}
	for _, tc := range []testCase{
		{
			name:     "a built package is its own artifact at the commit the revision pins",
			pkg:      runs("git", "git", "https://github.com/acme/paylib"),
			seam:     &asked{answer: "bafybuilt"},
			pointer:  pinned,
			artifact: "bafybuilt",
			kept:     true,
			asks:     built,
		},
		{
			name:     "and so is one built from this repository",
			pkg:      runs("", "", ""),
			seam:     &asked{answer: "bafybuilt"},
			pointer:  pinned,
			artifact: "bafybuilt",
			kept:     true,
			asks:     built,
		},
		{
			name:     "a revision pinning nothing for it asks with no commit",
			pkg:      runs("git", "git", "https://github.com/acme/paylib"),
			seam:     &asked{err: errUnbuilt},
			err:      errUnbuilt,
			asks:     registry.Identity{Project: "shop", Environment: "prod", Resource: thePackage},
			artifact: "",
		},
		{
			name:     "an image is its own reference and asks nothing",
			pkg:      runs(specs.PackageSourceKindImage, "image", "ghcr.io/acme/db:16"),
			seam:     &asked{answer: "never asked for"},
			pointer:  pinned,
			artifact: "ghcr.io/acme/db:16",
		},
		{
			name:     "a builtin has no artifact and asks nothing",
			pkg:      runs(specs.PackageSourceKindBuiltin, "builtin", "step"),
			seam:     &asked{answer: "never asked for"},
			pointer:  pinned,
			artifact: "", // shipped by the runtime; asking for one is the bug
		},
		{
			name:    "with no seam wired a built package is refused naming it",
			pkg:     runs("git", "git", "https://github.com/acme/paylib"),
			pointer: pinned,
			err:     ErrNoArtifact,
			says:    "package paylib",
		},
		{
			name:    "an unbuilt package must not resolve to nothing",
			pkg:     runs("git", "git", "https://github.com/acme/paylib"),
			seam:    &asked{err: errUnbuilt},
			pointer: pinned,
			err:     errUnbuilt,
			asks:    built,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A nil *asked is a nil interface, which is the node with no seam.
			var seam Artifacts
			if tc.seam != nil {
				seam = tc.seam
			}

			got, kept, err := resolving(seam).artifactOf(t.Context(), aWorkload, tc.pointer, tc.pkg)

			if tc.err != nil {
				require.ErrorIs(t, err, tc.err)
				if tc.says != "" {
					require.ErrorContains(t, err, tc.says)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.artifact, got)
			}
			require.Equal(t, tc.kept, kept)

			if tc.seam == nil {
				return
			}
			if tc.asks == (registry.Identity{}) {
				require.Zero(t, tc.seam.calls, "the seam was asked about a resource that names its own artifact")
				return
			}
			require.Equal(t, 1, tc.seam.calls)
			require.Equal(t, tc.asks, tc.seam.id)
		})
	}
}

var errUnbuilt = errors.New("not built yet")

func TestTwoWorkloadsNamingOnePackageRunTheSameBuild(t *testing.T) {
	seam := &asked{answer: "bafyoneartifact"}
	s := resolving(seam)
	shared := runs("git", "git", "https://github.com/acme/paylib")

	first, _, err := s.artifactOf(t.Context(), aWorkload, pinned, shared)
	require.NoError(t, err)

	other := aWorkload
	other.Name, other.Kind = "refunds", "worker"
	second, _, err := s.artifactOf(t.Context(), other, pinned, shared)
	require.NoError(t, err)

	require.Equal(t, first, second, "one package, one build")
	require.Equal(t, thePackage, seam.id.Resource, "the second asked about the package too, not about itself")
}

// ONE WORKLOAD IN TWO ENVIRONMENTS runs what each environment built of its package,
// even at one commit.
func TestEachEnvironmentRunsItsOwnBuild(t *testing.T) {
	seam := &asked{answer: "bafybuilt"}
	s := resolving(seam)
	pkg := runs("git", "git", "https://github.com/acme/paylib")
	for _, environment := range []string{"prod", "staging"} {
		at := aWorkload
		at.Environment = environment
		_, _, err := s.artifactOf(t.Context(), at, pinned, pkg)
		require.NoError(t, err)
		require.Equal(t, registry.Identity{Project: "shop", Environment: environment, Resource: thePackage, Commit: "c0ffee"}, seam.id)
	}
}
