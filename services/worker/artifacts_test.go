package worker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/invoke"
	manifests "github.com/taubyte/tau/services/manifests/client"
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

// WHAT A RESOURCE RUNS IS THE BUILD MANIFESTS NAMES, and a newer build is what runs
// once it is published.
func TestAResourceRunsWhatManifestsSaysWasBuilt(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Manifests, Worker}})
	artifacts := n.Artifacts()

	_, err := artifacts.Artifact(t.Context(), "shop", "prod", "function", "res")
	require.ErrorIs(t, err, ErrNotBuilt)
	require.ErrorContains(t, err, "shop/prod's res", "and it names what was not built")

	for _, cid := range []string{"bafyone", "bafytwo"} {
		require.NoError(t, n.Manifests().Local().PublishArtifact(t.Context(), manifests.Artifact{
			Project: "shop", Environment: "prod", Resource: "res", Commit: "c0ffee", Cid: cid,
		}))
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			got, err := artifacts.Artifact(t.Context(), "shop", "prod", "function", "res")
			assert.NoError(c, err)
			assert.Equal(c, cid, got)
		}, 10*time.Second, 20*time.Millisecond, "%s never ran", cid)
	}
}

// A MANIFESTS NOBODY REACHES IS NOT "NOTHING BUILT": the request fails as unreachable,
// rather than as a site with no build.
func TestAnUnreachableManifestsIsNotNothingBuilt(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{Worker}})

	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	_, err := n.Artifacts().Artifact(ctx, "shop", "prod", "function", "res")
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
