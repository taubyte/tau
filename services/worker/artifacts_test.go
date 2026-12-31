package worker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	registry "github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/registry/registrytest"
)

func TestAnAssetStoreIsEnoughToRunCode(t *testing.T) {
	mn := peertest.Net(t)
	// No container backend, no tier handed over — and a worker still starts, with
	// every tier that needs only the asset store.
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}}, withoutTiers())
	require.NotNil(t, n.Worker())

	// Both: a wasm component and a js function are what the smallest possible cloud
	// runs, and neither needs a daemon. A site's files are its gateway's to serve.
	require.ElementsMatch(t, []string{"wasm", "warp"}, tierNames(n))
}

// WHAT A RESOURCE RUNS IS THE ARTIFACT ITS REVISION NAMES: the project, the
// environment, the resource and the commit the revision pins, as the registry keeps
// it. The answer is cached, and a keep naming the same artifact again is what runs
// once the registry says so.
func TestAResourceRunsTheArtifactItsRevisionNames(t *testing.T) {
	mn := peertest.Net(t)
	// The registry keeps under what manifests says each deployment runs.
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Registry, Worker}})
	artifacts := n.Artifacts()
	id := registry.Identity{Project: "shop", Environment: "prod", Resource: "res", Commit: "c0ffee"}

	_, err := rpctest.Again(t, func() (string, error) {
		return artifacts.Artifact(t.Context(), registry.Identity{Project: "shop", Environment: "prod", Resource: "res"})
	})
	require.ErrorIs(t, err, ErrNotBuilt, "a revision pinning nothing for it")
	require.ErrorContains(t, err, "shop/prod's res", "and it names what was not built")

	kept := registry.New(n.host.Peer())
	t.Cleanup(func() { kept.Close() })
	// An answer is kept only once the index's session is live.
	require.Eventually(t, func() bool { return n.index.Live() == 1 }, 10*time.Second, 10*time.Millisecond)
	runs := func(id registry.Identity, content string) string {
		t.Helper()
		// A registry keeps nothing until its index has a leader.
		var k registry.Kept
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			var err error
			k, err = kept.Keep(t.Context(), id, registry.Limits{}, registrytest.Built(t, n.host.Peer(), []byte(content)))
			assert.NoError(c, err)
		}, 10*time.Second, 20*time.Millisecond, "%q was never kept", content)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			got, err := artifacts.Artifact(t.Context(), id)
			assert.NoError(c, err)
			assert.Equal(c, k.CID, got)
		}, 10*time.Second, 20*time.Millisecond, "%q never ran", content)
		return k.CID
	}
	runs(id, "built once")
	prod := runs(id, "built again")
	require.Equal(t, 1, n.index.Held(), "the answer is kept, and kept once")

	// ANOTHER ENVIRONMENT'S BUILD OF THE COMMIT is its own, and leaves prod's running.
	staging := id
	staging.Environment = "staging"
	require.NotEqual(t, prod, runs(staging, "built for staging"))
	got, err := rpctest.Again(t, func() (string, error) { return artifacts.Artifact(t.Context(), id) })
	require.NoError(t, err)
	require.Equal(t, prod, got)
	require.Equal(t, 2, n.index.Held())
}

// A COMMIT THE REGISTRY DOES NOT KEEP IS NOTHING BUILT: the deployment names an
// artifact nobody kept, so its site is broken rather than unknown.
func TestACommitTheRegistryDoesNotKeepIsNotBuilt(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Registry, Worker}})

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		_, err := n.Artifacts().Artifact(t.Context(), registry.Identity{Project: "shop", Environment: "prod", Resource: "res", Commit: "c0ffee"})
		assert.ErrorIs(c, err, ErrNotBuilt)
		assert.ErrorContains(c, err, "runs c0ffee, which the registry does not keep")
	}, 10*time.Second, 20*time.Millisecond)
	require.Zero(t, n.index.Held(), "an absence is asked again")
}

// A REGISTRY NOBODY REACHES IS NOT "NOTHING BUILT": the request fails as unreachable,
// rather than as a site with no build.
func TestAnUnreachableRegistryIsNotNothingBuilt(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}})

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err := n.Artifacts().Artifact(ctx, registry.Identity{Project: "shop", Environment: "prod", Resource: "res", Commit: "c0ffee"})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotBuilt)
}

func TestAnInjectedTierWins(t *testing.T) {
	mn := peertest.Net(t)
	injected := &tier{name: "wasm"}
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}}, WithRuntimes(injected))

	// One wasm, and it is the injected one; js is still built, because nothing
	// else answers for it.
	require.ElementsMatch(t, []string{"oci", "wasm", "warp"}, tierNames(n))
	var wasm []invoke.Runtime
	for _, rt := range n.Tiers() {
		if rt.Name() == "wasm" {
			wasm = append(wasm, rt)
		}
	}
	require.Equal(t, []invoke.Runtime{injected}, wasm)
}

func TestAWorkloadsOutputIsAssembledIntoLines(t *testing.T) {
	var lines []string
	w := logLine(func(line string) { lines = append(lines, line) })

	// One line arriving in three writes is one line.
	for _, part := range []string{"star", "ting the ", "handler\n"} {
		n, err := w.Write([]byte(part))
		require.NoError(t, err)
		require.Equal(t, len(part), n, "a writer reports what it took, not what it emitted")
	}
	require.Equal(t, []string{"starting the handler"}, lines)

	// Two lines in one write are two.
	lines = nil
	_, err := w.Write([]byte("one\ntwo\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"one", "two"}, lines)

	// A carriage return is the line ending's, not the message's.
	lines = nil
	_, err = w.Write([]byte("windows\r\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"windows"}, lines)

	// A blank line is not a log entry, and an unterminated one waits rather
	// than being emitted half-written.
	lines = nil
	_, err = w.Write([]byte("\n\nstill typ"))
	require.NoError(t, err)
	require.Empty(t, lines)

	_, err = w.Write([]byte("ing\n"))
	require.NoError(t, err)
	require.Equal(t, []string{"still typing"}, lines)
}

func TestAWorkloadsStreamsAreNamedByTheWorkload(t *testing.T) {
	stdout, stderr := workloadLog(invoke.Spec{Name: "shop/prod/function/checkout"})
	require.NotNil(t, stdout)
	require.NotNil(t, stderr)
	require.NotSame(t, stdout, stderr)

	// Writing to either is safe and reports what it took.
	n, err := stdout.Write([]byte("hello\n"))
	require.NoError(t, err)
	require.Equal(t, 6, n)

	n, err = stderr.Write([]byte("something broke\n"))
	require.NoError(t, err)
	require.Equal(t, 16, n)
}
