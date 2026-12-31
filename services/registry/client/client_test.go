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
	"github.com/ipfs/boxo/ipld/merkledag"
	"github.com/ipfs/go-cid"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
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
	stored []Stored
	limits []Limits
	asked  int
	forgot map[string][]uint64

	// refuse is every keep's answer; refusals, the first that many keeps'.
	refuse   error
	refusals int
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

// held is what the calling nodes hold, by cid, for a registry to fetch.
var held sync.Map

// holding is b as a calling node holds it, for a keep to name.
func holding(b []byte) Stored {
	c := merkledag.NewRawNode(b).Cid()
	held.Store(c.String(), b)
	return Stored{CID: c, Size: uint64(len(b)), From: holder()}
}

// holder is the calling node a keep names as holding its DAG.
var holder = sync.OnceValue(func() libp2ppeer.ID {
	id, err := libp2ppeer.Decode("12D3KooWD3eckifWpRn9wQpMG9R9hX3sD158z7EqHWmweQAJU5SA")
	if err != nil {
		panic(err)
	}
	return id
})

func (r *aRegistry) Keep(_ context.Context, req *connect.Request[registryv1.KeepRequest]) (*connect.Response[registryv1.KeepResponse], error) {
	id, err := IdentityOf(req.Msg.GetIdentity())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	root, err := cid.Decode(req.Msg.GetCid())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	from, err := libp2ppeer.Decode(req.Msg.GetFrom())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	r.mu.Lock()
	r.limits = append(r.limits, LimitsOf(req.Msg.GetLimits()))
	r.stored = append(r.stored, Stored{CID: root, Size: req.Msg.GetSize(), From: from})
	if r.refuse != nil && (r.refusals == 0 || len(r.stored) <= r.refusals) {
		r.mu.Unlock()
		return nil, r.refuse
	}
	b, ok := held.Load(root.String())
	if !ok {
		r.mu.Unlock()
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the node holding it gave nothing"))
	}
	a := Artifact{Identity: id, CID: root.String(), Size: req.Msg.GetSize(), Kept: time.UnixMilli(1700000000000)}
	r.kept[id], r.bytes[a.CID] = a, b.([]byte)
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

// kept is what a keep of b as id answers, b held by a calling node, sent again while
// what it answered is one to send again.
func kept(t *testing.T, k keeps, id Identity, l Limits, b []byte) (Kept, error) {
	t.Helper()
	s := holding(b)
	return rpctest.Again(t, func() (Kept, error) { return k.Keep(t.Context(), id, l, s) })
}

// keeps is what keeps an artifact: one registry node, or the registry as discovery
// reaches it.
type keeps interface {
	Keep(ctx context.Context, id Identity, limits Limits, stored Stored) (Kept, error)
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
		root := holding(b).CID.String()
		require.Equal(t, Artifact{Identity: shop, CID: root, Size: uint64(len(b)), Kept: time.UnixMilli(1700000000000)}, k.Artifact)
		reg.mu.Lock()
		require.Equal(t, b, reg.bytes[root], "the bytes kept are the bytes the calling node held")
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

	_, err := r.Keep(ctx, Identity{Project: "p", Commit: "c"}, Limits{}, holding(b))
	require.ErrorIs(t, err, ErrIncomplete)
	_, err = r.Resolve(ctx, Identity{Resource: "r"})
	require.ErrorIs(t, err, ErrIncomplete)

	// AN ARTIFACT IS ITS ENVIRONMENT'S: one naming none is no artifact at all, and
	// the registry is never asked about it.
	noEnvironment := shop
	noEnvironment.Environment = ""
	_, err = r.Keep(ctx, noEnvironment, Limits{}, holding(b))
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

// A KEEP NAMES ITS DAG and the node holding it, from one node and through discovery
// alike; one naming neither is never sent.
func TestAKeepNamesItsDAGAndTheNodeHoldingIt(t *testing.T) {
	ctx := t.Context()
	versions := int64(2)
	declared := Limits{Versions: &versions, Destinations: 1}
	b := bytes.Repeat([]byte("dag"), ChunkSize/2)
	want := holding(b)
	reg := carried(t, func(_ *aRegistry, caller, at taupeer.Node) {
		r := remoteAt(t, caller, at)
		k, err := kept(t, r, shop, declared, b)
		require.NoError(t, err)
		require.Equal(t, uint64(len(b)), k.Size)
		_, err = r.Keep(ctx, shop, declared, Stored{From: holder()})
		require.ErrorContains(t, err, "names its DAG's root")
		_, err = r.Keep(ctx, shop, declared, Stored{CID: want.CID})
		require.ErrorContains(t, err, "the node holding it")
	})
	reg.mu.Lock()
	require.Equal(t, []Stored{want}, reg.stored, "a keep naming no DAG or no node was sent")
	require.Equal(t, []Limits{declared}, reg.limits)
	reg.mu.Unlock()

	found := carried(t, func(_ *aRegistry, caller, _ taupeer.Node) {
		c := New(caller)
		t.Cleanup(func() { c.Close() })
		_, err := kept(t, c, shop, declared, b)
		require.NoError(t, err)
		_, err = c.Keep(ctx, Identity{Project: "p"}, declared, want)
		require.ErrorIs(t, err, ErrIncomplete)
	})
	found.mu.Lock()
	defer found.mu.Unlock()
	require.Equal(t, []Stored{want}, found.stored)
	require.Equal(t, b, found.bytes[want.CID.String()])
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

// A KEEP ANSWERED UNAVAILABLE IS SENT AGAIN through discovery, as a read is: sent
// again, it keeps the same artifact. One node answers as it answered.
func TestAKeepAnsweredUnavailableIsSentAgain(t *testing.T) {
	reg := newRegistry()
	reg.refuse, reg.refusals = connect.NewError(connect.CodeUnavailable, errors.New("held by too few")), 2
	r := remoteOf(t, reg)
	s := holding([]byte("again"))
	_, err := r.Keep(t.Context(), shop, Limits{}, s)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "one node is asked once")

	caller, _ := served(t, reg)
	rpc.SetRetry(caller, rpc.Retry{})
	c := New(caller)
	t.Cleanup(func() { c.Close() })
	k, err := c.Keep(t.Context(), shop, Limits{}, s)
	require.NoError(t, err)
	require.Equal(t, s.CID.String(), k.CID)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Len(t, reg.stored, 3, "the keep was not sent again until it was kept")
}

// A KEEP REFUSED for good is the registry's answer, never sent again.
func TestARefusedKeepIsTheRegistrysAnswer(t *testing.T) {
	reg := newRegistry()
	reg.refuse = connect.NewError(connect.CodeResourceExhausted, errors.New("past its size"))
	caller, _ := served(t, reg)
	c := New(caller)
	t.Cleanup(func() { c.Close() })
	_, err := rpctest.Again(t, func() (Kept, error) { return c.Keep(t.Context(), shop, Limits{}, holding([]byte("x"))) })
	require.ErrorIs(t, err, ErrOverSize)
	reg.mu.Lock()
	defer reg.mu.Unlock()
	require.Len(t, reg.stored, 1)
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
