package keyring

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
)

var (
	logger   = logging.Logger("tau.keyring")
	auditLog = logging.Logger("tau.keyring.audit")
)

func (srv *server) mount() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(keyringv1connect.NewKeyringServiceHandler(&keyringHandler{srv}, codec.Option()))
	mux.Handle(keyringv1connect.NewDealerServiceHandler(&dealerHandler{srv}, codec.Option()))
	return mux
}

// Client is this keyring as a client on its own node calls it, with no stream.
func (srv *server) Client() keyringv1connect.KeyringServiceClient { return &keyringHandler{srv} }

// keyringHandler is the keyring's surface. Its methods have the generated client's
// signatures, so a client on this node calls it directly.
type keyringHandler struct{ srv *server }

var (
	_ keyringv1connect.KeyringServiceHandler = (*keyringHandler)(nil)
	_ keyringv1connect.KeyringServiceClient  = (*keyringHandler)(nil)
)

func (h *keyringHandler) Rings(ctx context.Context, _ *connect.Request[keyringv1.Empty]) (*connect.Response[keyringv1.RingList], error) {
	all, err := h.srv.offered(ctx)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&keyringv1.RingList{Rings: all}), nil
}

func (h *keyringHandler) Store(ctx context.Context, req *connect.Request[keyringv1.StoreRequest]) (*connect.Response[keyringv1.Stored], error) {
	if err := h.srv.closing(); err != nil {
		return nil, wire(err)
	}
	if res, sent, err := onLeader(ctx, h.srv, req, keyringv1connect.KeyringServiceClient.Store); sent || err != nil {
		return res, err
	}
	stored, err := h.srv.store(req.Msg)
	audit(ctx, "store", req.Msg.GetRef(), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(stored), nil
}

// Key answers from this node, or from the leader for a version this node has not
// applied yet: a client told a key is not there must be able to believe it.
func (h *keyringHandler) Key(ctx context.Context, req *connect.Request[keyringv1.KeyRequest]) (*connect.Response[keyringv1.StoredKey], error) {
	k, err := h.srv.read(ctx, req.Msg.GetRef(), req.Msg.GetVersion(), req.Header().Get(sentHeader) != "")
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(clone(k)), nil
}

func (h *keyringHandler) Partial(ctx context.Context, req *connect.Request[keyringv1.KeyRequest]) (*connect.Response[keyringv1.PartialDecryption], error) {
	p, err := h.srv.partial(ctx, req.Msg.GetRef(), req.Msg.GetVersion())
	audit(ctx, "partial", req.Msg.GetRef(), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&keyringv1.PartialDecryption{Id: p.ID, D: p.D}), nil
}

func (h *keyringHandler) GenesisPartial(ctx context.Context, req *connect.Request[keyringv1.GenesisRequest]) (*connect.Response[keyringv1.PartialDecryption], error) {
	p, err := h.srv.genesisPartial(req.Msg)
	audit(ctx, "genesis-partial", req.Msg.GetRef(), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&keyringv1.PartialDecryption{Id: p.ID, D: p.D}), nil
}

func (h *keyringHandler) Delete(ctx context.Context, req *connect.Request[keyringv1.KeyRequest]) (*connect.Response[keyringv1.Empty], error) {
	if err := h.srv.closing(); err != nil {
		return nil, wire(err)
	}
	if res, sent, err := onLeader(ctx, h.srv, req, keyringv1connect.KeyringServiceClient.Delete); sent || err != nil {
		return res, err
	}
	err := h.srv.remove(req.Msg.GetRef(), req.Msg.GetVersion())
	audit(ctx, "delete", req.Msg.GetRef(), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&keyringv1.Empty{}), nil
}

func (h *keyringHandler) Health(context.Context, *connect.Request[keyringv1.Empty]) (*connect.Response[keyringv1.HealthState], error) {
	return connect.NewResponse(&keyringv1.HealthState{Healthy: h.srv.storage.Healthy()}), nil
}

// dealerHandler is ring generation between members.
type dealerHandler struct{ srv *server }

var _ keyringv1connect.DealerServiceHandler = (*dealerHandler)(nil)

func (h *dealerHandler) Contribute(ctx context.Context, req *connect.Request[keyringv1.Contribution]) (*connect.Response[keyringv1.Empty], error) {
	if err := h.srv.closing(); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	if err := h.srv.receive(ctx, req.Msg); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	return connect.NewResponse(&keyringv1.Empty{}), nil
}

// Replay answers with the contribution this node dealt to the caller, named by the
// authenticated connection, never by the request.
func (h *dealerHandler) Replay(ctx context.Context, req *connect.Request[keyringv1.ReplayRequest]) (*connect.Response[keyringv1.Contribution], error) {
	caller, err := rpc.RemotePeer(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("replay needs an identified caller"))
	}
	out, err := h.srv.replay(req.Msg.GetRing(), caller.String())
	if err != nil {
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	}
	return connect.NewResponse(out), nil
}

// sentHeader marks a write one keyring node sent on to the leader. Sent again it
// would be chasing leadership round the group; it is refused instead, to be retried.
const sentHeader = "Tau-Keyring-Sent"

var (
	errMoving   = errors.New("keyring: leadership is moving")
	errNoLeader = errors.New("keyring: the keyring has no leader to write it")
)

// onLeader makes a write on the leader when this node does not lead; sent says it was.
func onLeader[Req, Res any](
	ctx context.Context, srv *server, req *connect.Request[Req],
	call func(keyringv1connect.KeyringServiceClient, context.Context, *connect.Request[Req]) (*connect.Response[Res], error),
) (*connect.Response[Res], bool, error) {
	if srv.storage.Leading() {
		return nil, false, nil
	}
	if req.Header().Get(sentHeader) != "" {
		return nil, false, connect.NewError(connect.CodeUnavailable, errMoving)
	}
	id, err := srv.storage.Leader()
	if err != nil {
		return nil, false, connect.NewError(connect.CodeUnavailable, errors.Join(errNoLeader, err))
	}
	api, err := srv.keyringAt(id)
	if err != nil {
		return nil, false, connect.NewError(connect.CodeUnavailable, err)
	}
	out := connect.NewRequest(req.Msg)
	out.Header().Set(sentHeader, "1")
	res, err := call(api, ctx, out)
	return res, true, err
}

// wire carries this package's sentinels across the transport.
func wire(err error) error {
	switch {
	case errors.Is(err, ErrInvalidRef):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	default:
		return connect.NewError(connect.CodeUnavailable, err)
	}
}

// audit writes one line per operation on a key, naming the caller the transport
// authenticated; a call in this process is "local".
func audit(ctx context.Context, verb string, ref *keyringv1.KeyRef, err error) {
	caller := "local"
	if id, perr := rpc.RemotePeer(ctx); perr == nil {
		caller = id.String()
	}
	name := ""
	if ref != nil {
		name = keyDir(ref)
	}
	if err != nil {
		auditLog.Infof("caller=%s verb=%s key=%q outcome=denied error=%q", caller, verb, name, err)
		return
	}
	auditLog.Infof("caller=%s verb=%s key=%q outcome=ok", caller, verb, name)
}
