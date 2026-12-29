// Package client is how other services reach the registry: what builds made, kept
// under the project, the environment, the resource and the commit they were built
// for, and read by the cid of their bytes.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
)

// ChunkSize is how much of an artifact each message carries.
const ChunkSize = 256 << 10

var (
	// ErrNotFound is an artifact never kept, or bytes no registry node holds.
	ErrNotFound = errors.New("registry: not found")

	// ErrIncomplete is an identity missing a part.
	ErrIncomplete = errors.New("registry: an artifact is named by its project, its environment, its resource and its commit")

	// ErrOverSize is a keep refused because what its environment keeps would take
	// more than the environment's size.
	ErrOverSize = errors.New("registry: over the environment's size")
)

// Identity names an artifact: the project it belongs to, the environment and the id
// of the resource it was built for, and the commit it was built from. Each
// environment builds a commit for itself, so two environments' builds of one commit
// are two artifacts; when their bytes are the same, they are kept once.
//
// The environment is keyed as manifests keys a deployment's, as its name is: one
// DNS label in its one spelling, which the compile refuses any other.
type Identity struct {
	Project, Environment, Resource, Commit string
}

// Valid is nil for an identity with every part.
func (i Identity) Valid() error {
	if i.Project == "" || i.Environment == "" || i.Resource == "" || i.Commit == "" {
		return fmt.Errorf("%w: (%q, %q, %q, %q)", ErrIncomplete, i.Project, i.Environment, i.Resource, i.Commit)
	}
	return nil
}

// Artifact is one kept artifact: what names it, and its bytes' root.
type Artifact struct {
	Identity
	CID  string
	Size uint64
	Kept time.Time
}

// Kept is a Keep's answer: the artifact, and how many registry nodes held its
// bytes when it returned.
type Kept struct {
	Artifact
	Holders int
}

// Artifacts is the registry as a caller asks it.
type Artifacts interface {
	// Keep keeps content as the artifact id names, held to the limits its build's
	// revision declares, and returns once enough registry nodes hold it that losing
	// one loses nothing.
	Keep(ctx context.Context, id Identity, limits Limits, content io.Reader) (Kept, error)

	// KeepTree is Keep of a tar held as its files: each a DAG of its own under
	// one directory, so a file two artifacts hold is held once, as the layers two
	// images share are. A Read of it is a tar of those files.
	KeepTree(ctx context.Context, id Identity, limits Limits, archive io.Reader) (Kept, error)

	// Resolve is the artifact id names; ErrNotFound for one never kept.
	Resolve(ctx context.Context, id Identity) (Artifact, error)

	// Read is the bytes under cid, from whichever registry node holds them: a
	// tree's are a tar of its files.
	Read(ctx context.Context, cid string) (io.ReadCloser, error)
}

var (
	_ Artifacts = (*Remote)(nil)
	_ Artifacts = (*Client)(nil)
)

// Remote is one registry node.
type Remote struct {
	conn *rpc.Client
	svc  registryv1connect.RegistryServiceClient
}

func dial(h host.Host, at libp2ppeer.ID) (*Remote, error) {
	conn, err := rpc.NewClient(h, at, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: conn, svc: registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

// registries dials the registry as Artifacts.
type registries struct{}

func (registries) Dial(h host.Host, id libp2ppeer.ID) (Artifacts, error) { return dial(h, id) }

// Close closes the stream to the node.
func (r *Remote) Close() error {
	r.conn.Close()
	return nil
}

// Keep sends content in chunks after a head naming it and its limits, and an end
// saying how many bytes it was.
func (r *Remote) Keep(ctx context.Context, id Identity, limits Limits, content io.Reader) (Kept, error) {
	return r.keep(ctx, id, false, limits, content)
}

// KeepTree is Keep with a head saying the bytes are a tar, to be held as its files.
func (r *Remote) KeepTree(ctx context.Context, id Identity, limits Limits, archive io.Reader) (Kept, error) {
	return r.keep(ctx, id, true, limits, archive)
}

func (r *Remote) keep(ctx context.Context, id Identity, tree bool, limits Limits, content io.Reader) (Kept, error) {
	if err := id.Valid(); err != nil {
		return Kept{}, err
	}
	stream := r.svc.Keep(ctx)
	head := &registryv1.KeepRequest{Part: &registryv1.KeepRequest_Head{Head: &registryv1.KeepHead{Identity: WireIdentity(id), Tree: tree, Limits: WireLimits(limits)}}}
	if err := stream.Send(head); err != nil {
		return Kept{}, closed(stream, err)
	}
	buf := make([]byte, ChunkSize)
	var size uint64
	for {
		n, err := content.Read(buf)
		if n > 0 {
			if serr := stream.Send(&registryv1.KeepRequest{Part: &registryv1.KeepRequest_Chunk{Chunk: buf[:n]}}); serr != nil {
				return Kept{}, closed(stream, serr)
			}
			size += uint64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A SOURCE THAT FAILS closes the stream without its end, which the
			// registry refuses: only an end says the bytes before it are the whole
			// artifact.
			stream.CloseAndReceive()
			return Kept{}, err
		}
	}
	if err := stream.Send(&registryv1.KeepRequest{Part: &registryv1.KeepRequest_End{End: &registryv1.KeepEnd{Size: size}}}); err != nil {
		return Kept{}, closed(stream, err)
	}
	res, err := stream.CloseAndReceive()
	if err != nil {
		return Kept{}, Unwire(err)
	}
	a, err := ArtifactOf(res.Msg.GetArtifact())
	if err != nil {
		return Kept{}, err
	}
	return Kept{Artifact: a, Holders: int(res.Msg.GetHolders())}, nil
}

// closed is the registry's answer to a stream that stopped taking sends, which is
// why it stopped.
func closed(stream *connect.ClientStreamForClient[registryv1.KeepRequest, registryv1.KeepResponse], sent error) error {
	if _, err := stream.CloseAndReceive(); err != nil {
		return Unwire(err)
	}
	return sent
}

// Resolve asks the node for the artifact id names.
func (r *Remote) Resolve(ctx context.Context, id Identity) (Artifact, error) {
	if err := id.Valid(); err != nil {
		return Artifact{}, err
	}
	res, err := r.svc.Resolve(ctx, connect.NewRequest(&registryv1.ResolveRequest{Identity: WireIdentity(id)}))
	if err != nil {
		return Artifact{}, Unwire(err)
	}
	return ArtifactOf(res.Msg)
}

// Read streams the bytes under cid from the node, which asks a holder when it holds
// none.
func (r *Remote) Read(ctx context.Context, cid string) (io.ReadCloser, error) {
	return r.read(ctx, cid, false)
}

// Here is the bytes under cid this node holds itself, ErrNotFound when it holds
// none.
func (r *Remote) Here(ctx context.Context, cid string) (io.ReadCloser, error) {
	return r.read(ctx, cid, true)
}

func (r *Remote) read(ctx context.Context, cid string, here bool) (io.ReadCloser, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := r.svc.Read(ctx, connect.NewRequest(&registryv1.ReadRequest{Cid: cid, Here: here}))
	if err != nil {
		cancel()
		return nil, Unwire(err)
	}
	s := &streamed{stream: stream, cancel: cancel}
	// The first message, or the stream's error, before the reader is handed out:
	// bytes nobody holds are an error here, not on the first Read.
	if !stream.Receive() {
		err := stream.Err()
		s.Close()
		if err != nil {
			return nil, Unwire(err)
		}
		s.done = true
		return s, nil
	}
	s.buf = stream.Msg().GetChunk()
	return s, nil
}

// streamed is a Read's chunks as one reader.
type streamed struct {
	stream *connect.ServerStreamForClient[registryv1.ReadResponse]
	cancel context.CancelFunc
	buf    []byte
	done   bool
}

func (s *streamed) Read(p []byte) (int, error) {
	for len(s.buf) == 0 {
		if s.done || !s.stream.Receive() {
			s.done = true
			if err := s.stream.Err(); err != nil {
				return 0, Unwire(err)
			}
			return 0, io.EOF
		}
		s.buf = s.stream.Msg().GetChunk()
	}
	n := copy(p, s.buf)
	s.buf = s.buf[n:]
	return n, nil
}

func (s *streamed) Close() error {
	s.cancel()
	return s.stream.Close()
}

// Unwire is a status as the error it was sent as.
func Unwire(err error) error {
	switch connect.CodeOf(err) {
	case connect.CodeNotFound:
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case connect.CodeResourceExhausted:
		return fmt.Errorf("%w: %w", ErrOverSize, err)
	}
	return err
}

// WireIdentity is id as it crosses the wire.
func WireIdentity(id Identity) *registryv1.Identity {
	return &registryv1.Identity{Project: id.Project, Environment: id.Environment, Resource: id.Resource, Commit: id.Commit}
}

// IdentityOf is a wire identity, refused when it misses a part.
func IdentityOf(w *registryv1.Identity) (Identity, error) {
	id := Identity{Project: w.GetProject(), Environment: w.GetEnvironment(), Resource: w.GetResource(), Commit: w.GetCommit()}
	return id, id.Valid()
}

// Limits is what the revision a build belongs to declares of its environment: how
// many builds of each resource it keeps and how many bytes they may take in all, nil
// where it says nothing and the region's holds, and how many destinations it runs in.
// A keep is held to the limits of its build's own revision, so a push that changes
// them changes them for its own build.
type Limits struct {
	Versions, Size *int64
	Destinations   int
}

// WireLimits is l as it crosses the wire.
func WireLimits(l Limits) *registryv1.Limits {
	return &registryv1.Limits{Versions: l.Versions, Size: l.Size, Destinations: uint32(max(0, l.Destinations))}
}

// LimitsOf is wire limits; none is a revision declaring nothing.
func LimitsOf(w *registryv1.Limits) Limits {
	if w == nil {
		return Limits{}
	}
	l := Limits{Destinations: int(w.GetDestinations())}
	if w.Versions != nil {
		v := w.GetVersions()
		l.Versions = &v
	}
	if w.Size != nil {
		v := w.GetSize()
		l.Size = &v
	}
	return l
}

// WireArtifact is a as it crosses the wire.
func WireArtifact(a Artifact) *registryv1.Artifact {
	return &registryv1.Artifact{Identity: WireIdentity(a.Identity), Cid: a.CID, Size: a.Size, KeptUnixMs: a.Kept.UnixMilli()}
}

// ArtifactOf is a wire artifact, refused when its identity misses a part or it
// names no bytes.
func ArtifactOf(w *registryv1.Artifact) (Artifact, error) {
	id, err := IdentityOf(w.GetIdentity())
	if err != nil {
		return Artifact{}, err
	}
	if w.GetCid() == "" {
		return Artifact{}, fmt.Errorf("registry: artifact %v names no bytes", id)
	}
	return Artifact{Identity: id, CID: w.GetCid(), Size: w.GetSize(), Kept: time.UnixMilli(w.GetKeptUnixMs())}, nil
}

// Client is the registry as a client on a node reaches it: the node itself when it
// runs the registry, else a node its discovery finds.
type Client struct {
	node  taupeer.Node
	reach *rpc.Reacher[Artifacts]
}

// New is the registry as a client on n reaches it.
func New(n taupeer.Node) *Client {
	return &Client{node: n, reach: service.Reach(n, Protocol, registries{})}
}

// At is the registry node at id.
func (c *Client) At(id libp2ppeer.ID) (*Remote, error) { return dial(c.node.Host(), id) }

// Keep keeps content through a registry node discovery finds. A node that turns out
// not to be reached is replaced by another only while none of content was read:
// another attempt would keep what was left of it.
func (c *Client) Keep(ctx context.Context, id Identity, limits Limits, content io.Reader) (Kept, error) {
	return c.keep(ctx, id, false, limits, content)
}

// KeepTree keeps a tar as the tree of its files, through a node as Keep does.
func (c *Client) KeepTree(ctx context.Context, id Identity, limits Limits, archive io.Reader) (Kept, error) {
	return c.keep(ctx, id, true, limits, archive)
}

func (c *Client) keep(ctx context.Context, id Identity, tree bool, limits Limits, content io.Reader) (out Kept, err error) {
	src := &source{r: content}
	err = c.reach.Do(ctx, func(r Artifacts) error {
		if tree {
			out, err = r.KeepTree(ctx, id, limits, src)
		} else {
			out, err = r.Keep(ctx, id, limits, src)
		}
		if err != nil && src.read && rpc.Unreached(err) {
			return unsent{err}
		}
		return err
	})
	return out, err
}

// source is a keep's content, and whether any of it was read.
type source struct {
	r    io.Reader
	read bool
}

func (s *source) Read(p []byte) (int, error) {
	s.read = true
	return s.r.Read(p)
}

// unsent is a keep that reached no node after it read some of its content. It does
// not unwrap to the unreached call it was: it cannot be sent again.
type unsent struct{ err error }

func (u unsent) Error() string {
	return "registry: a keep that read its content reached no node: " + u.err.Error()
}

func (c *Client) Resolve(ctx context.Context, id Identity) (out Artifact, err error) {
	err = c.reach.Repeat(ctx, rpc.Reads{}, func(ctx context.Context, r Artifacts) error {
		out, err = r.Resolve(ctx, id)
		return err
	})
	return out, err
}

// Read is asked again until its stream opens. The stream outlives the call, so every
// attempt opens it on ctx rather than on the attempt's bound.
func (c *Client) Read(ctx context.Context, cid string) (out io.ReadCloser, err error) {
	err = c.reach.Repeat(ctx, rpc.Reads{}, func(_ context.Context, r Artifacts) error {
		out, err = r.Read(ctx, cid)
		return err
	})
	return out, err
}

// Close releases the stream to the node it last reached.
func (c *Client) Close() error { return c.reach.Close() }
