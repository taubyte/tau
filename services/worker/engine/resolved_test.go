package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

func TestATargetIsWorkedOutOncePerObjectAndItsArtifactReadOffEachRevision(t *testing.T) {
	h := newBareHarness(t, WithArtifacts(concocted{}))
	target := Target{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: "checkout"}

	first, err := h.Worker.Resolve(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, "registry/shop/prod/"+builtPackage+"@c0ffee", first.Artifact)
	require.NotEmpty(t, first.Reaches)

	// A CODE PUSH publishes the same object again, pinning the commit it built.
	_, err = h.Manifests.Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 2, Compiled: compiled(t),
		Builds: map[string]string{builtPackage: "decaf"},
	})
	require.NoError(t, err)
	again, err := h.Worker.Resolve(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, "registry/shop/prod/"+builtPackage+"@decaf", again.Artifact, "the commit moves without the object, so the artifact is read off each revision")
	require.Same(t, &first.Reaches[0], &again.Reaches[0], "and the rest is the spec worked out under this object, not worked out again")

	_, err = h.Worker.Resolve(t.Context(), Target{Project: "shop", Environment: "prod", Kind: specs.KindFunction, Name: "nobody"})
	require.Error(t, err, "a target that resolves to nothing is not kept")
}

func TestAPointerThatMovedIsResolvedAgain(t *testing.T) {
	var r resolutions
	d := manifests.Deployment{Project: "shop", Environment: "prod"}
	k := resolvedKey{kind: "function", name: "checkout"}

	_, ok := r.get(d, "obj-1", k)
	require.False(t, ok)
	r.put(d, "obj-1", k, resolvedSpec{pkg: ranPackage{ID: "QmOne"}})
	got, ok := r.get(d, "obj-1", k)
	require.True(t, ok)
	require.Equal(t, "QmOne", got.pkg.ID)

	_, ok = r.get(d, "obj-2", k)
	require.False(t, ok, "what was worked out under another object is not this one's")
	r.put(d, "obj-2", k, resolvedSpec{pkg: ranPackage{ID: "QmTwo"}})
	_, ok = r.get(d, "obj-1", k)
	require.False(t, ok, "and the deployment's old object is let go whole")
	require.Equal(t, resolvedKey{scope: "a/b", kind: "cache", name: "c"}, keyOf(Target{Scope: []string{"a", "b"}, Kind: "cache", Name: "c"}))
}
