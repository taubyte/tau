package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/samyfodil/musql/replication"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/filetree"
	"github.com/taubyte/tau/pkg/proto/codec"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/services/registry/client"
)

// errUnsettled is a resolve the node leading the index cannot answer yet.
var errUnsettled = errors.New("registry: the index's new leader has not applied what came before it")

// handler is the registry's protocol.
type handler struct{ s *server }

var _ registryv1connect.RegistryServiceHandler = handler{}

// Keep fetches the DAG from the node holding it, records it as the artifact and as
// held here, and waits for enough nodes to hold it. It answers with the artifact as
// the index keeps it, so a keep sent again answers as the first did.
func (h handler) Keep(ctx context.Context, req *connect.Request[registryv1.KeepRequest]) (*connect.Response[registryv1.KeepResponse], error) {
	s := h.s
	if err := s.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	id, err := client.IdentityOf(req.Msg.GetIdentity())
	if err != nil {
		return nil, invalid(err)
	}
	root, err := cid.Decode(req.Msg.GetCid())
	if err != nil {
		return nil, invalid(fmt.Errorf("registry: a keep names its DAG by its root, and %q is not a cid: %w", req.Msg.GetCid(), err))
	}
	from, err := libp2ppeer.Decode(req.Msg.GetFrom())
	if err != nil {
		return nil, invalid(fmt.Errorf("registry: a keep names the node holding its DAG, and %q is not a peer id: %w", req.Msg.GetFrom(), err))
	}
	stored := client.Stored{CID: root, Size: req.Msg.GetSize(), From: from}
	a, release, err := s.keep(ctx, id, stored, client.LimitsOf(req.Msg.GetLimits()), req.Header())
	if err != nil {
		return nil, err
	}
	defer release()
	holders, err := s.await(ctx, a.CID)
	if err != nil {
		return nil, err
	}
	if kept, err := s.index.resolve(ctx, id); err == nil && kept.CID == a.CID {
		a = kept
	}
	return connect.NewResponse(&registryv1.KeepResponse{Artifact: client.WireArtifact(a), Holders: uint32(holders)}), nil
}

// keep fetches stored's DAG and records it as id, held here. What it fetches is held
// while it is fetched; when it cannot be recorded, this node lets it go again,
// unless it held that DAG already for another artifact. What it kept is pinned until
// the release it returns: the record is the leader's once it returns, and this
// node's index may not have it yet, so its repair would read the root as one no
// artifact names.
func (s *server) keep(ctx context.Context, id client.Identity, stored client.Stored, said client.Limits, h http.Header) (client.Artifact, func(), error) {
	root := stored.CID
	release := s.pin(root)
	if err := s.fetched(ctx, stored); err != nil {
		release()
		return client.Artifact{}, nil, err
	}
	had, err := s.local.has(ctx, root)
	if err == nil && !had {
		err = s.local.hold(ctx, root)
	}
	if err != nil {
		release()
		return client.Artifact{}, nil, err
	}
	a := client.Artifact{Identity: id, CID: root.String(), Size: stored.Size, Kept: s.h.Now().Truncate(time.Millisecond)}
	if err := s.recorded(ctx, a, said, h); err != nil {
		release()
		if had {
			return client.Artifact{}, nil, err
		}
		return client.Artifact{}, nil, errors.Join(err, s.letGo(ctx, root))
	}
	return a, release, nil
}

// letGo forgets root as held here, after a keep that was never recorded: the repair
// would otherwise tell the index of a root no artifact names, to let it go a pass
// later.
func (s *server) letGo(ctx context.Context, root cid.Cid) error {
	if err := s.local.drop(context.WithoutCancel(ctx), root); err != nil {
		return fmt.Errorf("registry: forgetting %s, which was never recorded: %w", root, err)
	}
	return nil
}

// await waits until as many nodes hold root as the region's barrier says, capped by
// the registry nodes there are, this one among them as its own index says, and is
// how many do. It waits too until this node's own index names root: the keep's pin
// is let go once it returns, and a repair here reading a root it holds that no
// artifact names lets it go, wherever else it is. A keep that waited Keep and still
// has too few is Unavailable: what it kept stays, and the repair goes on placing it.
func (s *server) await(ctx context.Context, root string) (int, error) {
	region, err := s.region.Settings(ctx)
	if err != nil {
		return 0, connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: the region's settings: %w", err))
	}
	need := max(1, min(region.RegistryBarrier, len(s.placement())))
	deadline := time.NewTimer(s.timing.Keep)
	defer deadline.Stop()
	for {
		changed := s.changed.next()
		holders, err := s.index.holders(ctx, root)
		if err != nil {
			return 0, err
		}
		named, err := s.index.names(ctx, root)
		if err != nil {
			return 0, err
		}
		if named && len(holders) >= need && slices.Contains(holders, s.self.String()) {
			return len(holders), nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-deadline.C:
			return len(holders), connect.NewError(connect.CodeUnavailable,
				fmt.Errorf("registry: %s is held by %d of the %d nodes a keep waits for", root, len(holders), need))
		}
	}
}

// fetched fetches every block of stored's DAG this node lacks, from the node holding
// it, within Fetch, and checks that the DAG is whole and its files hold the bytes
// the keep said. A DAG this node cannot fetch whole is Unavailable, for the keep to
// be sent again: a block lost on the way is fetched again then.
func (s *server) fetched(ctx context.Context, stored client.Stored) error {
	fetch, cancel := context.WithTimeout(ctx, s.timing.Fetch)
	defer cancel()
	if err := s.blocks.fetch(fetch, stored.CID, []libp2ppeer.ID{stored.From}); err != nil {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: fetching %s from %s: %w", stored.CID, stored.From, err))
	}
	whole, err := s.blocks.complete(ctx, stored.CID)
	if err != nil {
		return err
	}
	if !whole {
		return connect.NewError(connect.CodeUnavailable, fmt.Errorf("registry: %s is not here whole after its fetch", stored.CID))
	}
	size, err := filetree.Size(ctx, s.blocks.local, stored.CID)
	if err != nil {
		return err
	}
	if size != stored.Size {
		return invalid(fmt.Errorf("registry: the keep says %s holds %d bytes, and its files hold %d", stored.CID, stored.Size, size))
	}
	return nil
}

// Resolve answers from this node's index, bound for a reader that caches it to the
// artifact's own key, and asks the node writing the index when this one has not heard
// of the artifact yet: that answer is not this node's to bind. Not found is an
// artifact never kept, which only the node writing the index says, and only once it
// had applied what was written before it led. Short of that, as with no node writing
// the index to ask, it is Unavailable, as a write is.
func (h handler) Resolve(ctx context.Context, req *connect.Request[registryv1.ResolveRequest]) (*connect.Response[registryv1.Artifact], error) {
	s := h.s
	id, err := client.IdentityOf(req.Msg.GetIdentity())
	if err != nil {
		return nil, invalid(err)
	}
	settled := s.db.Group().Settled()
	a, bound, err := protocolcache.Bound(s.watches, req.Header(), func() (client.Artifact, protocolcache.Depends, error) {
		var d protocolcache.Depends
		d.Read(artifactKey(id))
		a, err := s.index.resolve(ctx, id)
		return a, d, err
	})
	if errors.Is(err, client.ErrNotFound) {
		conn, werr := s.db.Writer(req.Header())
		if werr != nil {
			return nil, werr
		}
		if conn == nil && !settled {
			return nil, connect.NewError(connect.CodeUnavailable, errUnsettled)
		}
		if conn == nil {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}
		defer conn.Close()
		return registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option()).Resolve(ctx, raftsql.Sent(req.Msg))
	}
	if err != nil {
		return nil, err
	}
	return protocolcache.MarkedResponse(connect.NewResponse(client.WireArtifact(a)), bound), nil
}

// Watch is a reader's session over the artifacts it resolved and caches.
func (h handler) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.s.watches.Watch(ctx, stream)
}

// Forget releases entries a reader no longer caches.
func (h handler) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.s.watches.Forget(req.Msg)), nil
}

// Read streams root from the blocks here when this node holds it, and from a node
// that holds it otherwise, unless the caller asked for this node's copy alone.
func (h handler) Read(ctx context.Context, req *connect.Request[registryv1.ReadRequest], stream *connect.ServerStream[registryv1.ReadResponse]) error {
	s := h.s
	root, err := cid.Decode(req.Msg.GetCid())
	if err != nil {
		return invalid(fmt.Errorf("registry: %q is not a cid: %w", req.Msg.GetCid(), err))
	}
	release := s.pin(root)
	held, err := s.local.has(ctx, root)
	if err != nil {
		release()
		return err
	}
	if held {
		r, err := s.blocks.read(ctx, root)
		if err == nil {
			defer release()
			defer r.Close()
			return send(stream, r)
		}
		if !ipld.IsNotFound(err) {
			release()
			return err
		}
	}
	release()
	if req.Msg.GetHere() {
		return connect.NewError(connect.CodeNotFound, fmt.Errorf("%w: %s is not held here", client.ErrNotFound, root))
	}
	return s.forward(ctx, root, stream)
}

// forward streams root from another node the index says holds it, the ones
// discovery finds first: a holder long gone is still named until it comes back to
// let go.
func (s *server) forward(ctx context.Context, root cid.Cid, stream *connect.ServerStream[registryv1.ReadResponse]) error {
	holders, err := s.index.holders(ctx, root.String())
	if err != nil {
		return err
	}
	known := s.peers.Known()
	var live, rest []libp2ppeer.ID
	for _, p := range holders {
		id, err := libp2ppeer.Decode(p)
		if err != nil || id == s.self {
			continue
		}
		if slices.Contains(known, id) {
			live = append(live, id)
		} else {
			rest = append(rest, id)
		}
	}
	// A HOLDER THE READ DID NOT REACH, or whose answer was lost, may hold it still: it
	// is asked again, as a client asks a service it cannot reach yet, until the node's
	// retry runs out.
	var (
		answered, again []error
		served          bool
		sent            error
	)
	pending := append(live, rest...)
	rpc.RetryOf(s.h.Peer()).Do(ctx, func() error {
		var unanswered []libp2ppeer.ID
		again = nil
		for _, id := range pending {
			r, err := s.here(ctx, id, root)
			if err == nil {
				served, sent = true, send(stream, r)
				r.Close()
				return nil
			}
			if connect.CodeOf(err) == connect.CodeUnavailable || rpc.Unreached(err) {
				unanswered, again = append(unanswered, id), append(again, err)
			} else {
				answered = append(answered, err)
			}
		}
		pending = unanswered
		if len(pending) == 0 {
			return nil
		}
		return errors.Join(again...)
	})
	if served {
		return sent
	}
	errs := append([]error{fmt.Errorf("%w: no node holds %s", client.ErrNotFound, root)}, answered...)
	return connect.NewError(connect.CodeNotFound, errors.Join(append(errs, again...)...))
}

// here is what the node at id holds itself of root, read through a stream of its own
// that closes with the reader.
func (s *server) here(ctx context.Context, id libp2ppeer.ID, root cid.Cid) (io.ReadCloser, error) {
	remote, err := s.reach.At(id)
	if err != nil {
		return nil, err
	}
	r, err := remote.Here(ctx, root.String())
	if err != nil {
		remote.Close()
		return nil, err
	}
	return heldThere{ReadCloser: r, remote: remote}, nil
}

// heldThere is a read of a holder's own copy, and the stream it came on.
type heldThere struct {
	io.ReadCloser
	remote *client.Remote
}

func (h heldThere) Close() error {
	err := h.ReadCloser.Close()
	h.remote.Close()
	return err
}

// send streams r in chunks.
func send(stream *connect.ServerStream[registryv1.ReadResponse], r io.Reader) error {
	buf := make([]byte, client.ChunkSize)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if serr := stream.Send(&registryv1.ReadResponse{Chunk: buf[:n]}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// Record writes an artifact and its first holder, on the node writing the index.
func (h handler) Record(ctx context.Context, req *connect.Request[registryv1.RecordRequest]) (*connect.Response[registryv1.RecordResponse], error) {
	a, err := client.ArtifactOf(req.Msg.GetArtifact())
	if err != nil {
		return nil, invalid(err)
	}
	if _, err := libp2ppeer.Decode(req.Msg.GetHolder()); err != nil {
		return nil, invalid(fmt.Errorf("registry: the holder %q is not a peer: %w", req.Msg.GetHolder(), err))
	}
	if err := h.s.recordAs(ctx, a, req.Msg.GetHolder(), client.LimitsOf(req.Msg.GetLimits()), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&registryv1.RecordResponse{}), nil
}

// Held marks a node as holding a root, or as no longer holding it, on the node
// writing the index.
func (h handler) Held(ctx context.Context, req *connect.Request[registryv1.HeldRequest]) (*connect.Response[registryv1.HeldResponse], error) {
	if _, err := cid.Decode(req.Msg.GetCid()); err != nil {
		return nil, invalid(fmt.Errorf("registry: %q is not a cid: %w", req.Msg.GetCid(), err))
	}
	if _, err := libp2ppeer.Decode(req.Msg.GetHolder()); err != nil {
		return nil, invalid(fmt.Errorf("registry: the holder %q is not a peer: %w", req.Msg.GetHolder(), err))
	}
	if err := h.s.holdAs(ctx, req.Msg.GetCid(), req.Msg.GetHolder(), req.Msg.GetHeld(), req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&registryv1.HeldResponse{}), nil
}

// record writes a as kept and held here, held to said, wherever the index is
// written.
func (s *server) record(ctx context.Context, a client.Artifact, said client.Limits, h http.Header) error {
	return s.recordAs(ctx, a, s.self.String(), said, h)
}

// recorded records a kept here, waiting out an index with no node to write it for
// as long as a client waits for a service: its bytes are here, and a keep that sent
// them cannot be sent again. A record is the same row each time it is written, so
// one whose answer was lost on its way from the leader is written again too.
func (s *server) recorded(ctx context.Context, a client.Artifact, said client.Limits, h http.Header) error {
	var refused error
	err := rpc.RetryOf(s.h.Peer()).Do(ctx, func() error {
		err := s.record(ctx, a, said, h)
		if connect.CodeOf(err) == connect.CodeUnavailable || rpc.Lost(err) {
			return err
		}
		refused = err
		return nil
	})
	return errors.Join(err, refused)
}

func (s *server) recordAs(ctx context.Context, a client.Artifact, holder string, said client.Limits, h http.Header) error {
	conn, err := s.db.Writer(h)
	if err != nil {
		return err
	}
	if conn == nil {
		l, err := s.keeping(ctx, a.Identity, said)
		if err != nil {
			return err
		}
		return written(s.index.record(ctx, a, holder, l))
	}
	defer conn.Close()
	_, err = registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		Record(ctx, raftsql.Sent(&registryv1.RecordRequest{Artifact: client.WireArtifact(a), Holder: holder, Limits: client.WireLimits(said)}))
	return err
}

// hold marks this node as holding root, or as no longer holding it, wherever the
// index is written.
func (s *server) hold(ctx context.Context, root cid.Cid, held bool) error {
	return s.holdAs(ctx, root.String(), s.self.String(), held, nil)
}

func (s *server) holdAs(ctx context.Context, root, holder string, held bool, h http.Header) error {
	conn, err := s.db.Writer(h)
	if err != nil {
		return err
	}
	if conn == nil {
		return written(s.index.hold(ctx, root, holder, held))
	}
	defer conn.Close()
	_, err = registryv1connect.NewRegistryServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		Held(ctx, raftsql.Sent(&registryv1.HeldRequest{Cid: root, Holder: holder, Held: held}))
	return err
}

// written is a write to the index as the wire says it: one that found this node no
// longer leading, or leading before it applied all before it, is Unavailable, to be
// retried, and a keep past its environment's size is ResourceExhausted. Leadership
// can go, or the group stop taking writes, between musql's check and raft's apply,
// and raft then says so itself.
func written(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, replication.ErrNotWriter),
		errors.Is(err, raft.ErrNotLeader),
		errors.Is(err, raft.ErrLeadershipLost),
		errors.Is(err, raft.ErrFrozen),
		errors.Is(err, raft.ErrShutdown):
		return connect.NewError(connect.CodeUnavailable, err)
	case errors.Is(err, client.ErrOverSize):
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

func invalid(err error) error { return connect.NewError(connect.CodeInvalidArgument, err) }
