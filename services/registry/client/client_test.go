package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// aRegistry keeps what it is sent whole, by identity, and reads it back by the cid
// it named it. What it resolves is bound for a reader that caches it, and a keep
// tells that reader the identity changed.
type aRegistry struct {
	registryv1connect.UnimplementedRegistryServiceHandler

	watches *protocolcache.Server

	mu     sync.Mutex
	kept   map[Identity]Artifact
	bytes  map[string][]byte
	here   []bool
	ended  []bool
	trees  []bool
	limits []Limits
	asked  int
	forgot map[string][]uint64

	// refuse is every keep's answer once its head came.
	refuse error
	// cut ends every read after its first chunk.
	cut error
	// opens, when set, holds every session's opening until it is closed.
	opens chan struct{}
}

func newRegistry() *aRegistry {
	return &aRegistry{
		watches: protocolcache.NewServer(protocolcache.DefaultLimits, nil),
		kept:    map[Identity]Artifact{},
		bytes:   map[string][]byte{},
		forgot:  map[string][]uint64{},
	}
}

func indexKey(id Identity) string {
	return id.Project + "/" + id.Environment + "/" + id.Resource + "/" + id.Commit
}

func (r *aRegistry) resolves() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asked
}

func (r *aRegistry) released() map[string][]uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.forgot
}

func (r *aRegistry) Keep(_ context.Context, stream *connect.ClientStream[registryv1.KeepRequest]) (*connect.Response[registryv1.KeepResponse], error) {
	if !stream.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no head"))
	}
	id, err := IdentityOf(stream.Msg().GetHead().GetIdentity())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	r.mu.Lock()
	r.limits = append(r.limits, LimitsOf(stream.Msg().GetHead().GetLimits()))
	r.mu.Unlock()
	if r.refuse != nil {
		return nil, r.refuse
	}
	r.mu.Lock()
	r.trees = append(r.trees, stream.Msg().GetHead().GetTree())
	r.mu.Unlock()
	var body bytes.Buffer
	ended := false
	for stream.Receive() {
		switch part := stream.Msg().GetPart().(type) {
		case *registryv1.KeepRequest_Chunk:
			body.Write(part.Chunk)
		case *registryv1.KeepRequest_End:
			ended = uint64(body.Len()) == part.End.GetSize()
		}
	}
	r.mu.Lock()
	r.ended = append(r.ended, ended)
	if !ended {
		r.mu.Unlock()
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no end"))
	}
	a := Artifact{Identity: id, CID: "bafy-" + id.Commit, Size: uint64(body.Len()), Kept: time.UnixMilli(1700000000000)}
	r.kept[id], r.bytes[a.CID] = a, body.Bytes()
	r.mu.Unlock()
	r.watches.Changed(indexKey(id))
	return connect.NewResponse(&registryv1.KeepResponse{Artifact: WireArtifact(a), Holders: 2}), nil
}

func (r *aRegistry) Resolve(_ context.Context, req *connect.Request[registryv1.ResolveRequest]) (*connect.Response[registryv1.Artifact], error) {
	id, err := IdentityOf(req.Msg.GetIdentity())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	r.mu.Lock()
	r.asked++
	r.mu.Unlock()
	a, bound, err := protocolcache.Bound(r.watches, req.Header(), func() (Artifact, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(indexKey(id))
		r.mu.Lock()
		defer r.mu.Unlock()
		a, ok := r.kept[id]
		if !ok {
			return Artifact{}, d, connect.NewError(connect.CodeNotFound, errors.New("never kept"))
		}
		return a, d, nil
	})
	if err != nil {
		return nil, err
	}
	return protocolcache.MarkedResponse(connect.NewResponse(WireArtifact(a)), bound), nil
}

func (r *aRegistry) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	if r.opens != nil {
		select {
		case <-r.opens:
		case <-ctx.Done():
			return nil
		}
	}
	return r.watches.Watch(ctx, stream)
}

func (r *aRegistry) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	r.mu.Lock()
	r.forgot[req.Msg.GetSession()] = append(r.forgot[req.Msg.GetSession()], req.Msg.GetEntries()...)
	r.mu.Unlock()
	return connect.NewResponse(r.watches.Forget(req.Msg)), nil
}

func (r *aRegistry) Read(_ context.Context, req *connect.Request[registryv1.ReadRequest], stream *connect.ServerStream[registryv1.ReadResponse]) error {
	r.mu.Lock()
	b, ok := r.bytes[req.Msg.GetCid()]
	r.here = append(r.here, req.Msg.GetHere())
	r.mu.Unlock()
	if !ok {
		return connect.NewError(connect.CodeNotFound, errors.New("held nowhere"))
	}
	for len(b) > 0 {
		n := min(len(b), ChunkSize)
		if err := stream.Send(&registryv1.ReadResponse{Chunk: b[:n]}); err != nil {
			return err
		}
		if r.cut != nil {
			return r.cut
		}
		b = b[n:]
	}
	return nil
}

// served is r on a node of its own, and a node running nothing that reaches it.
func served(t *testing.T, r *aRegistry) (caller taupeer.Node, at taupeer.Node) {
	t.Helper()
	return serve(t, peertest.Net(t), r)
}

// carried runs step against a registry of its own, on a node of its own reached
// from another, each run on fresh nodes of one network, until a run the network
// carried without a fault between the two. What that registry was sent, step sent,
// once each: a call the network refused or lost the answer of is sent again, and a
// session it broke ends. Each run's step checks its answers; what it saw that only
// a network carrying everything promises, the test checks of the last run alone.
func carried(t *testing.T, step func(r *aRegistry, caller, at taupeer.Node)) *aRegistry {
	t.Helper()
	mn := peertest.Net(t)
	for {
		r := newRegistry()
		caller, at := serve(t, mn, r)
		faulted := mn.Faulted(caller.ID(), at.ID())
		step(r, caller, at)
		if mn.Faulted(caller.ID(), at.ID()) == faulted {
			return r
		}
	}
}

// remoteAt is the registry at at, as caller reaches it.
func remoteAt(t *testing.T, caller, at taupeer.Node) *Remote {
	t.Helper()
	remote, err := New(caller).At(at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	return remote
}

// serve is r on a node of mn's, and another that reaches it.
func serve(t *testing.T, mn *taupeer.Mocknet, r *aRegistry) (caller taupeer.Node, at taupeer.Node) {
	t.Helper()
	at, caller = mn.Mock(t.Context()), mn.Mock(t.Context())
	t.Cleanup(at.Close)
	t.Cleanup(caller.Close)
	t.Cleanup(r.watches.Close)
	rpc.SetRetry(caller, rpc.Retry{For: 50 * time.Millisecond})
	mux := http.NewServeMux()
	mux.Handle(registryv1connect.NewRegistryServiceHandler(r, codec.Option()))
	srv, err := rpc.Listen(t.Context(), at.Host(), Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	servicetest.Meet(t, mn, caller, at, Protocol)
	return caller, at
}

func remoteOf(t *testing.T, r *aRegistry) *Remote {
	t.Helper()
	caller, at := served(t, r)
	return remoteAt(t, caller, at)
}

// reads is what reads an artifact's bytes: one registry node, or the registry as
// discovery reaches it.
type reads interface {
	Read(ctx context.Context, cid string) (io.ReadCloser, error)
}

// heldBy reads only what its node holds itself.
type heldBy struct{ r *Remote }

func (h heldBy) Read(ctx context.Context, cid string) (io.ReadCloser, error) {
	return h.r.Here(ctx, cid)
}

// readAll is what r answers of a read of cid, read whole, sent again from its start
// while what it answered is one to send again.
func readAll(t *testing.T, r reads, cid string) ([]byte, error) {
	t.Helper()
	return rpctest.Again(t, func() ([]byte, error) {
		rc, err := r.Read(t.Context(), cid)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(rc)
	})
}

// kept is what a keep of b as id answers, sent again while what it answered is one
// to send again.
func kept(t *testing.T, k keeps, id Identity, l Limits, b []byte) (Kept, error) {
	t.Helper()
	return rpctest.Again(t, func() (Kept, error) { return k.Keep(t.Context(), id, l, bytes.NewReader(b)) })
}

// keptTree is kept, of a tar kept as its tree.
func keptTree(t *testing.T, k keeps, id Identity, l Limits, archive []byte) (Kept, error) {
	t.Helper()
	return rpctest.Again(t, func() (Kept, error) { return k.KeepTree(t.Context(), id, l, bytes.NewReader(archive)) })
}

// keeps is what keeps an artifact: one registry node, or the registry as discovery
// reaches it.
type keeps interface {
	Keep(ctx context.Context, id Identity, limits Limits, content io.Reader) (Kept, error)
	KeepTree(ctx context.Context, id Identity, limits Limits, archive io.Reader) (Kept, error)
}

// resolved is what r answers of id, asked again while what it answered is one to
// send again.
func resolved(t *testing.T, r resolver, id Identity) (Artifact, error) {
	t.Helper()
	return rpctest.Again(t, func() (Artifact, error) { return r.Resolve(t.Context(), id) })
}

// resolver is what resolves an identity: a registry node, the registry as discovery
// reaches it, or an index caching it.
type resolver interface {
	Resolve(ctx context.Context, id Identity) (Artifact, error)
}

var shop = Identity{Project: "c2a0d8b4-6f1e-4a43-9d22-7a8a5e9f0b11", Environment: "prod", Resource: "5f9a7c1e-2b3d-4e8f-a1c4-6d7e8f9a0b12", Commit: "c1"}

// WHAT A BUILD'S REVISION DECLARES crosses with its keep: a count and a size where
// it says them, none where it says nothing, and its destinations.
func TestAKeepCarriesTheLimitsItsRevisionDeclares(t *testing.T) {
	versions, size := int64(3), int64(1<<20)
	declared := Limits{Versions: &versions, Size: &size, Destinations: 2}
	reg := carried(t, func(_ *aRegistry, caller, at taupeer.Node) {
		r := remoteAt(t, caller, at)
		for i, l := range []Limits{declared, {Size: &size}, {}} {
			_, err := kept(t, r, Identity{Project: shop.Project, Environment: shop.Environment, Resource: shop.Resource, Commit: fmt.Sprintf("c%d", i)}, l, []byte("abc"))
			require.NoError(t, err)
		}
	})
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Equal(t, []Limits{declared, {Size: &size}, {}}, reg.limits)
	require.Equal(t, Limits{}, LimitsOf(nil), "no limits is a revision declaring nothing")
}

func TestAnArtifactCrossesTheWireWhole(t *testing.T) {
	ctx := t.Context()
	b := bytes.Repeat([]byte("artifact"), ChunkSize/3)
	var r *Remote
	reg := carried(t, func(reg *aRegistry, caller, at taupeer.Node) {
		r = remoteAt(t, caller, at)
		k, err := kept(t, r, shop, Limits{}, b)
		require.NoError(t, err)
		require.Equal(t, 2, k.Holders)
		require.Equal(t, Artifact{Identity: shop, CID: "bafy-c1", Size: uint64(len(b)), Kept: time.UnixMilli(1700000000000)}, k.Artifact)
		reg.mu.Lock()
		require.Equal(t, b, reg.bytes["bafy-c1"], "the bytes kept are the bytes sent, across chunks")
		reg.mu.Unlock()

		a, err := resolved(t, r, shop)
		require.NoError(t, err)
		require.Equal(t, k.Artifact, a)
		got, err := readAll(t, r, a.CID)
		require.NoError(t, err)
		require.Equal(t, b, got)
		got, err = readAll(t, heldBy{r}, a.CID)
		require.NoError(t, err)
		require.Equal(t, b, got)
	})
	reg.mu.Lock()
	require.Equal(t, []bool{false, true}, reg.here, "a read through the node may ask another; one here may not")
	reg.mu.Unlock()

	_, err := r.Keep(ctx, Identity{Project: "p", Commit: "c"}, Limits{}, bytes.NewReader(b))
	require.ErrorIs(t, err, ErrIncomplete)
	_, err = r.Resolve(ctx, Identity{Resource: "r"})
	require.ErrorIs(t, err, ErrIncomplete)

	// AN ARTIFACT IS ITS ENVIRONMENT'S: one naming none is no artifact at all, and
	// the registry is never asked about it.
	noEnvironment := shop
	noEnvironment.Environment = ""
	_, err = r.Keep(ctx, noEnvironment, Limits{}, bytes.NewReader(b))
	require.ErrorIs(t, err, ErrIncomplete)
	require.ErrorContains(t, err, "its environment")
	_, err = r.Resolve(ctx, noEnvironment)
	require.ErrorIs(t, err, ErrIncomplete)
	_, err = IdentityOf(&registryv1.Identity{Project: shop.Project, Resource: shop.Resource, Commit: shop.Commit})
	require.ErrorIs(t, err, ErrIncomplete, "nor one sent naming none")
	back, err := IdentityOf(WireIdentity(shop))
	require.NoError(t, err)
	require.Equal(t, shop, back, "the environment crosses the wire")
}

// A TREE IS SAID SO IN THE HEAD, from one node and through discovery alike, and
// its bytes and its limits cross the wire as any keep's do.
func TestAKeptTreeSaysSoInItsHead(t *testing.T) {
	ctx := t.Context()
	versions := int64(2)
	declared := Limits{Versions: &versions, Destinations: 1}
	archive := bytes.Repeat([]byte("tar"), ChunkSize/2)
	reg := carried(t, func(_ *aRegistry, caller, at taupeer.Node) {
		r := remoteAt(t, caller, at)
		k, err := keptTree(t, r, shop, declared, archive)
		require.NoError(t, err)
		require.Equal(t, uint64(len(archive)), k.Size)
		_, err = kept(t, r, shop, Limits{}, []byte("bytes"))
		require.NoError(t, err)
	})

	reg.mu.Lock()
	require.Equal(t, []bool{true, false}, reg.trees)
	require.Equal(t, []Limits{declared, {}}, reg.limits)
	reg.mu.Unlock()

	found := carried(t, func(_ *aRegistry, caller, _ taupeer.Node) {
		c := New(caller)
		t.Cleanup(func() { c.Close() })
		_, err := keptTree(t, c, shop, declared, archive)
		require.NoError(t, err)
		_, err = c.KeepTree(ctx, Identity{Project: "p"}, declared, bytes.NewReader(archive))
		require.ErrorIs(t, err, ErrIncomplete)
	})

	found.mu.Lock()
	defer found.mu.Unlock()
	require.Equal(t, []bool{true}, found.trees)
	require.Equal(t, []Limits{declared}, found.limits)
	require.Equal(t, archive, found.bytes["bafy-c1"])
}

func TestARegistryFoundByDiscoveryIsReached(t *testing.T) {
	caller, _ := served(t, newRegistry())
	// The caller waits for the registry as a node does: a dropped connection makes its
	// discovery doubt the registry for longer than the moment a test node is given.
	rpc.SetRetry(caller, rpc.Retry{})
	c := New(caller)
	t.Cleanup(func() { c.Close() })
	k, err := kept(t, c, shop, Limits{}, []byte("abc"))
	require.NoError(t, err)
	a, err := resolved(t, c, shop)
	require.NoError(t, err)
	require.Equal(t, k.Artifact, a)
	got, err := readAll(t, c, a.CID)
	require.NoError(t, err)
	require.Equal(t, []byte("abc"), got)
}

// AN INDEX KEEPS WHAT A REGISTRY ANSWERED on a live session until that registry says
// it changed: asked again, it asks nothing; kept again, it reads the new artifact.
// What no registry kept is asked each time, and an identity missing a part is never
// asked at all.
func TestAnIndexKeepsAnAnswerUntilItsRegistrySaysItChanged(t *testing.T) {
	ctx := t.Context()
	var absent, held, cached, after int
	carried(t, func(r *aRegistry, caller, _ taupeer.Node) {
		c := New(caller)
		t.Cleanup(func() { c.Close() })
		x := c.Index()
		t.Cleanup(func() { x.Close() })

		_, err := x.Resolve(ctx, Identity{Project: "p"})
		require.ErrorIs(t, err, ErrIncomplete)
		require.Zero(t, r.resolves())
		for range 2 {
			_, err = resolved(t, x, shop)
			require.ErrorIs(t, err, ErrNotFound)
		}
		absent = r.resolves()
		require.Zero(t, x.Held(), "an absence is not kept")

		require.Eventually(t, func() bool { return x.Live() == 1 }, 10*time.Second, 10*time.Millisecond,
			"an answer is kept only once a session on its registry is live")
		first, err := kept(t, c, shop, Limits{}, []byte("abc"))
		require.NoError(t, err)
		a, err := resolved(t, x, shop)
		require.NoError(t, err)
		require.Equal(t, first.Artifact, a)
		held, cached = x.Held(), r.resolves()
		a, err = resolved(t, x, shop)
		require.NoError(t, err)
		require.Equal(t, first.Artifact, a)
		after = r.resolves()

		again, err := kept(t, c, shop, Limits{}, []byte("abcdef"))
		require.NoError(t, err)
		require.NotEqual(t, first.Artifact, again.Artifact)
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			a, err := x.Resolve(ctx, shop)
			assert.NoError(ct, err)
			assert.Equal(ct, again.Artifact, a)
		}, 10*time.Second, 20*time.Millisecond)

		require.NoError(t, x.Close())
		require.Zero(t, x.Live())
	})
	require.Equal(t, 2, absent, "an absence is asked again")
	require.Equal(t, 1, held)
	require.Equal(t, cached, after, "a kept answer is not asked again")
}

// AN ANSWER READ BEFORE THE INDEX'S SESSION IS LIVE IS KEPT ONLY UNTIL IT IS: the index
// opens its session in the background, so what it reads first is read unwatched, and
// asked again, bound, once the session goes live.
func TestAnIndexAsksAgainWhatItReadBeforeItsSessionWasLive(t *testing.T) {
	var unwatched, asked, after int
	carried(t, func(r *aRegistry, caller, _ taupeer.Node) {
		r.opens = make(chan struct{})
		c := New(caller)
		t.Cleanup(func() { c.Close() })
		x := c.Index()
		t.Cleanup(func() { x.Close() })

		first, err := kept(t, c, shop, Limits{}, []byte("abc"))
		require.NoError(t, err)
		a, err := resolved(t, x, shop)
		require.NoError(t, err)
		require.Equal(t, first.Artifact, a)
		unwatched = x.Held()
		require.Zero(t, x.Live())

		close(r.opens)
		require.Eventually(t, func() bool { return x.Live() == 1 }, 10*time.Second, 10*time.Millisecond)
		asked = r.resolves()
		for range 2 {
			a, err = resolved(t, x, shop)
			require.NoError(t, err)
			require.Equal(t, first.Artifact, a)
		}
		after = r.resolves()
	})
	require.Equal(t, 1, unwatched, "held unwatched")
	require.Equal(t, asked+1, after, "asked once more, bound, then kept")
}

// A RELEASE REACHES THE REGISTRY on the session the reader opened there, naming the
// entries it no longer caches.
func TestARemoteReleasesWhatItForgotOnItsSession(t *testing.T) {
	ctx := t.Context()
	var session string
	r := carried(t, func(_ *aRegistry, caller, at taupeer.Node) {
		remote := remoteAt(t, caller, at)
		stream, err := remote.Watch(ctx)
		if err == nil && !stream.Receive() {
			err = stream.Err()
		}
		if err != nil {
			require.True(t, rpctest.SendAgain(err), "a session that did not open is one to open again: %v", err)
			return
		}
		session = stream.Msg().GetReady().GetSession()
		require.NotEmpty(t, session)
		require.NoError(t, rpctest.Sent(t, func() error { return remote.Forget(ctx, session, []uint64{7, 9}) }))
	})
	require.Equal(t, map[string][]uint64{session: {7, 9}}, r.released())
}

func TestWhatNoRegistryHoldsIsNotFound(t *testing.T) {
	ctx := t.Context()
	r := remoteOf(t, newRegistry())
	_, err := resolved(t, r, shop)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the status stays readable")
	_, err = rpctest.Again(t, func() (io.ReadCloser, error) { return r.Read(ctx, "bafy-none") })
	require.ErrorIs(t, err, ErrNotFound, "before the reader is handed out, not on its first Read")
	require.NotErrorIs(t, Unwire(connect.NewError(connect.CodeUnavailable, errors.New("x"))), ErrNotFound)
}

func TestAKeepPastItsEnvironmentsSizeIsOverSize(t *testing.T) {
	err := Unwire(connect.NewError(connect.CodeResourceExhausted, errors.New("past its 20GiB")))
	require.ErrorIs(t, err, ErrOverSize)
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "the status stays readable")
	require.ErrorContains(t, err, "past its 20GiB")
	require.NotErrorIs(t, Unwire(connect.NewError(connect.CodeNotFound, errors.New("x"))), ErrOverSize)
}

func TestAnEmptyArtifactReadsAsNothing(t *testing.T) {
	r := remoteOf(t, newRegistry())
	k, err := kept(t, r, shop, Limits{}, nil)
	require.NoError(t, err)
	require.Zero(t, k.Size)
	got, err := readAll(t, r, k.CID)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestAReadCutShortSaysWhy(t *testing.T) {
	ctx := t.Context()
	reg := newRegistry()
	reg.cut = connect.NewError(connect.CodeUnavailable, errors.New("the holder went"))
	r := remoteOf(t, reg)
	k, err := kept(t, r, shop, Limits{}, bytes.Repeat([]byte("x"), 2*ChunkSize))
	require.NoError(t, err)
	rc, err := r.Read(ctx, k.CID)
	if err == nil {
		_, err = io.ReadAll(rc)
		rc.Close()
	}
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a read that broke off is not a short artifact")
}

// failing reads after, then fails with err.
type failing struct {
	after []byte
	err   error
}

func (f *failing) Read(p []byte) (int, error) {
	if len(f.after) == 0 {
		return 0, f.err
	}
	n := copy(p, f.after)
	f.after = f.after[n:]
	return n, nil
}

func TestASourceThatFailsSendsNoEnd(t *testing.T) {
	ctx := t.Context()
	broken := errors.New("the build's output went away")
	reg := carried(t, func(reg *aRegistry, caller, _ taupeer.Node) {
		c := New(caller)
		t.Cleanup(func() { c.Close() })
		_, err := rpctest.Again(t, func() (Kept, error) {
			return c.Keep(ctx, shop, Limits{}, &failing{after: []byte("half"), err: broken})
		})
		require.ErrorIs(t, err, broken)
		_, err = resolved(t, c, shop)
		require.ErrorIs(t, err, ErrNotFound)
		reg.mu.Lock()
		defer reg.mu.Unlock()
		require.NotContains(t, reg.ended, true, "the registry was told the bytes were whole")
	})
	require.Eventually(t, func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return len(reg.ended) > 0
	}, 10*time.Second, 10*time.Millisecond, "the registry never heard the keep end")
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Equal(t, []bool{false}, reg.ended, "the registry was told the bytes were whole")
}

func TestARefusedKeepIsTheRegistrysAnswer(t *testing.T) {
	reg := newRegistry()
	reg.refuse = connect.NewError(connect.CodeUnavailable, errors.New("held by too few"))
	r := remoteOf(t, reg)
	_, err := r.Keep(t.Context(), shop, Limits{}, bytes.NewReader(bytes.Repeat([]byte("x"), 8*ChunkSize)))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

func TestAnArtifactNamesItsBytes(t *testing.T) {
	_, err := ArtifactOf(&registryv1.Artifact{Identity: WireIdentity(shop)})
	require.Error(t, err)
	_, err = ArtifactOf(&registryv1.Artifact{Identity: &registryv1.Identity{Project: "p"}, Cid: "bafy"})
	require.ErrorIs(t, err, ErrIncomplete)
	a := Artifact{Identity: shop, CID: "bafy", Size: 3, Kept: time.UnixMilli(42)}
	back, err := ArtifactOf(WireArtifact(a))
	require.NoError(t, err)
	require.Equal(t, a, back)
}

// A keep that read some of its content before its call turned out never to have
// reached a node is not one to try again: the next attempt would keep the rest.
func TestAKeepThatReadItsContentIsNotTriedAgain(t *testing.T) {
	mn := peertest.Net(t)
	from, gone := mn.Mock(t.Context()), mn.Mock(t.Context())
	t.Cleanup(from.Close)
	gone.Close()
	conn, err := rpc.NewClient(from.Host(), gone.ID(), Protocol)
	require.NoError(t, err)
	defer conn.Close()
	_, err = registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		Resolve(t.Context(), connect.NewRequest(&registryv1.ResolveRequest{}))
	require.True(t, rpc.Unreached(err), "a call to a node that is gone never reached it: %v", err)
	require.False(t, rpc.Unreached(unsent{err}))
	require.ErrorContains(t, unsent{err}, err.Error())

	src := &source{r: bytes.NewReader([]byte("x"))}
	require.False(t, src.read)
	io.ReadAll(src)
	require.True(t, src.read)
}
