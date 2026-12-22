package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
)

// aRegistry keeps what it is sent whole, by identity, and reads it back by the cid
// it named it.
type aRegistry struct {
	registryv1connect.UnimplementedRegistryServiceHandler

	mu    sync.Mutex
	kept  map[Identity]Artifact
	bytes map[string][]byte
	here  []bool
	ended []bool

	// refuse is every keep's answer once its head came.
	refuse error
	// cut ends every read after its first chunk.
	cut error
}

func newRegistry() *aRegistry {
	return &aRegistry{kept: map[Identity]Artifact{}, bytes: map[string][]byte{}}
}

func (r *aRegistry) Keep(_ context.Context, stream *connect.ClientStream[registryv1.KeepRequest]) (*connect.Response[registryv1.KeepResponse], error) {
	if !stream.Receive() {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no head"))
	}
	id, err := IdentityOf(stream.Msg().GetHead().GetIdentity())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if r.refuse != nil {
		return nil, r.refuse
	}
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
	defer r.mu.Unlock()
	r.ended = append(r.ended, ended)
	if !ended {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("no end"))
	}
	a := Artifact{Identity: id, CID: "bafy-" + id.Commit, Size: uint64(body.Len()), Kept: time.UnixMilli(1700000000000)}
	r.kept[id], r.bytes[a.CID] = a, body.Bytes()
	return connect.NewResponse(&registryv1.KeepResponse{Artifact: WireArtifact(a), Holders: 2}), nil
}

func (r *aRegistry) Resolve(_ context.Context, req *connect.Request[registryv1.ResolveRequest]) (*connect.Response[registryv1.Artifact], error) {
	id, err := IdentityOf(req.Msg.GetIdentity())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.kept[id]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("never kept"))
	}
	return connect.NewResponse(WireArtifact(a)), nil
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
	mn := peertest.Net(t)
	at, caller = mn.Mock(t.Context()), mn.Mock(t.Context())
	t.Cleanup(at.Close)
	t.Cleanup(caller.Close)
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
	remote, err := New(caller).At(at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	return remote
}

// reading reads an artifact whole, from a read that must have opened.
type reading struct{ t *testing.T }

func (rd reading) all(r io.ReadCloser, err error) ([]byte, error) {
	rd.t.Helper()
	require.NoError(rd.t, err)
	defer r.Close()
	return io.ReadAll(r)
}

var shop = Identity{Project: "c2a0d8b4-6f1e-4a43-9d22-7a8a5e9f0b11", Resource: "5f9a7c1e-2b3d-4e8f-a1c4-6d7e8f9a0b12", Commit: "c1"}

func TestAnArtifactCrossesTheWireWhole(t *testing.T) {
	ctx := t.Context()
	reg := newRegistry()
	r := remoteOf(t, reg)
	b := bytes.Repeat([]byte("artifact"), ChunkSize/3)
	k, err := r.Keep(ctx, shop, bytes.NewReader(b))
	require.NoError(t, err)
	require.Equal(t, 2, k.Holders)
	require.Equal(t, Artifact{Identity: shop, CID: "bafy-c1", Size: uint64(len(b)), Kept: time.UnixMilli(1700000000000)}, k.Artifact)
	reg.mu.Lock()
	require.Equal(t, b, reg.bytes["bafy-c1"], "the bytes kept are the bytes sent, across chunks")
	reg.mu.Unlock()

	a, err := r.Resolve(ctx, shop)
	require.NoError(t, err)
	require.Equal(t, k.Artifact, a)
	got, err := reading{t}.all(r.Read(ctx, a.CID))
	require.NoError(t, err)
	require.Equal(t, b, got)
	got, err = reading{t}.all(r.Here(ctx, a.CID))
	require.NoError(t, err)
	require.Equal(t, b, got)
	reg.mu.Lock()
	require.Equal(t, []bool{false, true}, reg.here, "a read through the node may ask another; one here may not")
	reg.mu.Unlock()

	_, err = r.Keep(ctx, Identity{Project: "p", Commit: "c"}, bytes.NewReader(b))
	require.ErrorIs(t, err, ErrIncomplete)
	_, err = r.Resolve(ctx, Identity{Resource: "r"})
	require.ErrorIs(t, err, ErrIncomplete)
}

func TestARegistryFoundByDiscoveryIsReached(t *testing.T) {
	ctx := t.Context()
	caller, _ := served(t, newRegistry())
	c := New(caller)
	t.Cleanup(func() { c.Close() })
	k, err := c.Keep(ctx, shop, bytes.NewReader([]byte("abc")))
	require.NoError(t, err)
	a, err := c.Resolve(ctx, shop)
	require.NoError(t, err)
	require.Equal(t, k.Artifact, a)
	got, err := reading{t}.all(c.Read(ctx, a.CID))
	require.NoError(t, err)
	require.Equal(t, []byte("abc"), got)
}

func TestWhatNoRegistryHoldsIsNotFound(t *testing.T) {
	ctx := t.Context()
	r := remoteOf(t, newRegistry())
	_, err := r.Resolve(ctx, shop)
	require.ErrorIs(t, err, ErrNotFound)
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the status stays readable")
	_, err = r.Read(ctx, "bafy-none")
	require.ErrorIs(t, err, ErrNotFound, "before the reader is handed out, not on its first Read")
	require.NotErrorIs(t, Unwire(connect.NewError(connect.CodeUnavailable, errors.New("x"))), ErrNotFound)
}

func TestAnEmptyArtifactReadsAsNothing(t *testing.T) {
	ctx := t.Context()
	r := remoteOf(t, newRegistry())
	k, err := r.Keep(ctx, shop, bytes.NewReader(nil))
	require.NoError(t, err)
	require.Zero(t, k.Size)
	got, err := reading{t}.all(r.Read(ctx, k.CID))
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestAReadCutShortSaysWhy(t *testing.T) {
	ctx := t.Context()
	reg := newRegistry()
	reg.cut = connect.NewError(connect.CodeUnavailable, errors.New("the holder went"))
	r := remoteOf(t, reg)
	k, err := r.Keep(ctx, shop, bytes.NewReader(bytes.Repeat([]byte("x"), 2*ChunkSize)))
	require.NoError(t, err)
	_, err = reading{t}.all(r.Read(ctx, k.CID))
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
	reg := newRegistry()
	caller, _ := served(t, reg)
	c := New(caller)
	t.Cleanup(func() { c.Close() })
	broken := errors.New("the build's output went away")
	_, err := c.Keep(ctx, shop, &failing{after: []byte("half"), err: broken})
	require.ErrorIs(t, err, broken)
	require.Eventually(t, func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return len(reg.ended) == 1 && !reg.ended[0]
	}, 10*time.Second, 10*time.Millisecond, "the registry was told the bytes were whole")
	_, err = c.Resolve(ctx, shop)
	require.ErrorIs(t, err, ErrNotFound)
}

func TestARefusedKeepIsTheRegistrysAnswer(t *testing.T) {
	reg := newRegistry()
	reg.refuse = connect.NewError(connect.CodeUnavailable, errors.New("held by too few"))
	r := remoteOf(t, reg)
	_, err := r.Keep(t.Context(), shop, bytes.NewReader(bytes.Repeat([]byte("x"), 8*ChunkSize)))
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
