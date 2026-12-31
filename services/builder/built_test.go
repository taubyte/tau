package builder

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	registry "github.com/taubyte/tau/services/registry/client"
)

// aRegistry answers a keep with keepErr and a resolve with resolveErr, and records
// what each keep named. During, when set, runs inside each keep.
type aRegistry struct {
	mu         sync.Mutex
	keeps      []registry.Stored
	keepErr    error
	resolveErr error
	during     func()
}

func (r *aRegistry) Keep(_ context.Context, id registry.Identity, _ registry.Limits, s registry.Stored) (registry.Kept, error) {
	if r.during != nil {
		r.during()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keeps = append(r.keeps, s)
	if r.keepErr != nil {
		return registry.Kept{}, r.keepErr
	}
	return registry.Kept{Artifact: registry.Artifact{Identity: id, CID: s.CID.String(), Size: s.Size}}, nil
}

func (r *aRegistry) Resolve(_ context.Context, id registry.Identity) (registry.Artifact, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolveErr != nil {
		return registry.Artifact{}, r.resolveErr
	}
	return registry.Artifact{Identity: id}, nil
}

func (r *aRegistry) set(keepErr, resolveErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keepErr, r.resolveErr = keepErr, resolveErr
}

func aBuilder(t *testing.T) (peer.Node, *onNode) {
	t.Helper()
	n := peertest.Net(t).Mock(t.Context())
	t.Cleanup(n.Close)
	o, err := newOnNode(n)
	require.NoError(t, err)
	return n, o
}

func held(t *testing.T, o *onNode) []peer.Pin {
	t.Helper()
	pins, err := o.pins.List(t.Context())
	require.NoError(t, err)
	return pins
}

func checkout(commit string) registry.Identity {
	return registry.Identity{Project: "shop", Environment: "prod", Resource: "checkout", Commit: commit}
}

func unavailable() error { return connect.NewError(connect.CodeUnavailable, errors.New("no leader")) }

// A BUILD IS HELD ON ITS NODE until the registry keeps it: the keep names the DAG, its
// size and the node, and once kept, the builder lets go of it.
func TestABuildIsHeldUntilTheRegistryKeepsIt(t *testing.T) {
	n, o := aBuilder(t)
	reg := &aRegistry{}
	reg.during = func() {
		require.Len(t, held(t, o), 1, "the build is pinned while its keep is sent")
	}
	k := kept{artifacts: reg, built: o}
	out, err := k.Keep(t.Context(), checkout("c1"), registry.Limits{}, bytes.NewReader([]byte("a wasm module")))
	require.NoError(t, err)
	require.Len(t, reg.keeps, 1)
	s := reg.keeps[0]
	require.Equal(t, uint64(len("a wasm module")), s.Size)
	require.Equal(t, n.ID(), s.From)
	require.Equal(t, s.CID.String(), out.CID)
	require.Empty(t, held(t, o), "the registry holds it, so the builder does not")
}

// A KEEP THE REGISTRY REFUSED for good lets the build go; one it could not answer
// keeps it, for a recheck to ask about.
func TestAKeepNotAnsweredKeepsTheBuild(t *testing.T) {
	_, o := aBuilder(t)
	reg := &aRegistry{keepErr: connect.NewError(connect.CodeInvalidArgument, errors.New("size"))}
	k := kept{artifacts: reg, built: o}
	_, err := k.Keep(t.Context(), checkout("c1"), registry.Limits{}, bytes.NewReader([]byte("x")))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	require.Empty(t, held(t, o))

	reg.set(unavailable(), nil)
	_, err = k.Keep(t.Context(), checkout("c2"), registry.Limits{}, bytes.NewReader([]byte("y")))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	pins := held(t, o)
	require.Len(t, pins, 1, "a keep not answered leaves the build held")
	id, ok := identityOf(pins[0].Ref)
	require.True(t, ok)
	require.Equal(t, checkout("c2"), id)
	require.Equal(t, reg.keeps[1].CID, pins[0].Cid)
}

// A RECHECK lets go of what the registry answers for, kept or never kept, and holds
// what it cannot answer for yet. It leaves alone a build whose keep is being sent,
// and a pin it did not make.
func TestARecheckLetsGoOfWhatTheRegistryAnswersFor(t *testing.T) {
	ctx := t.Context()
	_, o := aBuilder(t)
	reg := &aRegistry{keepErr: unavailable()}
	k := kept{artifacts: reg, built: o}
	for _, c := range []string{"c1", "c2"} {
		_, err := k.Keep(ctx, checkout(c), registry.Limits{}, bytes.NewReader([]byte(c)))
		require.Error(t, err)
	}
	other := reg.keeps[0].CID
	require.NoError(t, o.pins.Pin(ctx, "not a build", other, peer.Block))

	reg.set(nil, unavailable())
	require.NoError(t, o.settle(ctx, reg))
	require.Len(t, held(t, o), 3, "nothing the registry could not answer for is let go")

	reg.set(nil, registry.ErrNotFound)
	reg.during = func() {
		require.NoError(t, o.settle(ctx, reg))
		require.Len(t, held(t, o), 2, "the build being kept stays, the others go")
	}
	_, err := k.Keep(ctx, checkout("c3"), registry.Limits{}, bytes.NewReader([]byte("c3")))
	require.NoError(t, err)
	pins := held(t, o)
	require.Len(t, pins, 1)
	require.Equal(t, "not a build", pins[0].Ref)
}

// THE RECHECKS run from the start and every period, and stop at Close.
func TestTheRechecksRunUntilClosed(t *testing.T) {
	_, o := aBuilder(t)
	reg := &aRegistry{keepErr: unavailable()}
	_, err := kept{artifacts: reg, built: o}.Keep(t.Context(), checkout("c1"), registry.Limits{}, bytes.NewReader([]byte("x")))
	require.Error(t, err)
	require.NoError(t, o.Close(), "a builder not rechecking closes")

	reg.set(nil, unavailable())
	o.start(reg, 10*time.Millisecond)
	time.Sleep(30 * time.Millisecond)
	require.Len(t, held(t, o), 1)
	reg.set(nil, nil)
	require.Eventually(t, func() bool { return len(held(t, o)) == 0 }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, o.Close())
}

// A TAR IS HELD AS ITS FILES, its size theirs; what is not one is no build.
func TestATreeBuildIsHeldAsItsFiles(t *testing.T) {
	_, o := aBuilder(t)
	reg := &aRegistry{}
	k := kept{artifacts: reg, built: o}
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	require.NoError(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "index.json", Size: 2, Mode: 0o600}))
	_, err := tw.Write([]byte("{}"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	_, err = k.KeepTree(t.Context(), checkout("c1"), registry.Limits{}, &b)
	require.NoError(t, err)
	require.Equal(t, uint64(2), reg.keeps[0].Size)

	_, err = k.KeepTree(t.Context(), checkout("c2"), registry.Limits{}, bytes.NewReader(bytes.Repeat([]byte("no tar "), 100)))
	require.Error(t, err)
	_, err = k.Keep(t.Context(), checkout("c3"), registry.Limits{}, io.MultiReader(bytes.NewReader([]byte("x")), errReader{}))
	require.Error(t, err)
	_, err = k.Keep(t.Context(), registry.Identity{}, registry.Limits{}, bytes.NewReader([]byte("x")))
	require.Error(t, err, "an identity missing its parts is pinned under none")
	require.Len(t, reg.keeps, 1, "nothing that is no build is sent")
	require.Empty(t, held(t, o))
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("the pipe broke") }

// A REF NOT MADE FOR A BUILD names no identity.
func TestARefNotMadeForABuildNamesNoIdentity(t *testing.T) {
	ref, err := refOf(checkout("c1"))
	require.NoError(t, err)
	id, ok := identityOf(ref)
	require.True(t, ok)
	require.Equal(t, checkout("c1"), id)
	for _, ref := range []string{
		"other",
		builtPin + "!!",
		builtPin + base64.RawURLEncoding.EncodeToString([]byte{0xff}),
		builtPin,
	} {
		_, ok := identityOf(ref)
		require.False(t, ok, ref)
	}
}
