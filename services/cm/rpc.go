package cm

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cache/v1/cachev1connect"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raftsql"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

var (
	auditLog = logging.Logger("tau.cm.audit")
	storeLog = logging.Logger("tau.cm.store")
)

func (s *Store) mount() http.Handler {
	mux := http.NewServeMux()
	s.handle(mux)
	return mux
}

// handle mounts the certificate, domain and generated-domain services on mux, the
// sealed service cm's other nodes hand this one their writes on, and this node's
// copy of the DNS-01 values, which a node starting later pulls the values presented
// before it from.
func (s *Store) handle(mux *http.ServeMux) {
	mux.Handle(cmv1connect.NewCertificateServiceHandler(handler{s}, codec.Option()))
	mux.Handle(cmv1connect.NewDomainServiceHandler(handler{s}, codec.Option()))
	mux.Handle(cmv1connect.NewGeneratedDomainServiceHandler(generatedHandler{s}, codec.Option()))
	mux.Handle(cmv1connect.NewSrvServiceHandler(srvHandler{s}, codec.Option()))
	mux.Handle(cmv1connect.NewSealedServiceHandler(sealedHandler{s}, codec.Option()))
	if s.challenges != nil {
		mux.Handle(cachev1connect.NewCacheSyncServiceHandler(s.challenges.Copies(), codec.Option()))
	}
}

// handler is the generated surface. Its unary methods have the generated client's
// signatures, so a Client on a cm node calls them without a stream.
type handler struct{ s *Store }

var (
	_ cmv1connect.CertificateServiceHandler = handler{}
	_ cmv1connect.DomainServiceHandler      = handler{}
	_ cmv1connect.DomainServiceClient       = handler{}
)

func (h handler) Certificate(ctx context.Context, req *connect.Request[cmv1.CertificateRequest]) (*connect.Response[cmv1.Issued], error) {
	if ref := req.Msg.GetCertificate(); ref != nil {
		k, err := h.s.newestHeld(ctx, ref, req.Msg.GetProvided())
		if err != nil {
			return nil, wire(err)
		}
		return connect.NewResponse(k.record), nil
	}
	name := cmclient.Normal(req.Msg.GetName())
	if h.s.cfg.InZone(name) {
		name = h.s.cfg.Served(name)
	}
	k, err := h.s.newest(ctx, name)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(k.record), nil
}

// Obtain hands the caller name's newest issuance with its key, ordering one when it
// must. Sent with a session and an entry, the answer is bound to the name's
// issuances: a reader caching it is told of a newer one. One this node must order
// and does not lead cm's database to is ordered by the node that does, whose
// answer is handed on unbound, for the reader to ask again once it is kept here.
func (h handler) Obtain(ctx context.Context, req *connect.Request[cmv1.ObtainRequest]) (*connect.Response[cmv1.Obtained], error) {
	var (
		d    declared
		name string
		err  error
	)
	project := req.Msg.GetCertificate() != nil
	if project {
		d, err = declaredOf(req.Msg)
		name = d.String()
	} else {
		name, err = h.s.served(req.Msg)
	}
	if err != nil {
		return nil, wire(err)
	}
	var key []byte
	obtain := func() (*kept, protocolcache.Depends, error) {
		clear(key)
		var (
			k    *kept
			deps protocolcache.Depends
			err  error
		)
		if project {
			k, key, deps, err = h.s.obtainFor(ctx, d)
		} else {
			k, key, deps, err = h.s.obtain(ctx, name)
		}
		return k, deps, err
	}
	k, bound, err := protocolcache.Bound(h.s.watches, req.Header(), obtain)
	if errors.Is(err, errElsewhere) {
		res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Obtain)
		if sent {
			audit(ctx, name, err)
			return res, err
		}
		k, bound, err = protocolcache.Bound(h.s.watches, req.Header(), obtain)
	}
	audit(ctx, name, err)
	if err != nil {
		return nil, wire(err)
	}
	res := connect.NewResponse(&cmv1.Obtained{Chain: k.record.GetChain(), Key: key, NotAfter: k.leaf.NotAfter.Unix(), Issuance: k.record.GetKey().GetName()})
	return protocolcache.MarkedResponse(res, bound), nil
}

// Upload keeps a project's provided certificate, on the node leading cm's database.
func (h handler) Upload(ctx context.Context, req *connect.Request[cmv1.UploadRequest]) (*connect.Response[cmv1.Issued], error) {
	if res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Upload); sent {
		return res, err
	}
	k, err := h.s.upload(ctx, req.Msg)
	ref := req.Msg.GetCertificate()
	auditUpload(ctx, "certificate "+ref.GetId()+" of project "+ref.GetProject(), err)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(k.record), nil
}

// Challenge answers a CA's HTTP-01 request a gateway hands on, from this node's copy
// of the open challenges. One missing there is asked of the node leading cm's
// database, once: that node orders, and holds what it opened before the CA looks,
// so a copy the opening has not reached yet does not fail the order.
func (h handler) Challenge(ctx context.Context, req *connect.Request[cmv1.ChallengeRequest]) (*connect.Response[cmv1.ChallengeAnswer], error) {
	answer, err := h.s.challenge(ctx, req.Msg.GetHost(), req.Msg.GetToken())
	if errors.Is(err, cmclient.ErrNoAnswer) && req.Header().Get(raftsql.SentHeader) == "" {
		if res, sent, err := onLeader(ctx, h.s, req.Header(), req.Msg, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Challenge); sent {
			return res, err
		}
	}
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&cmv1.ChallengeAnswer{KeyAuthorization: answer}), nil
}

// Watch is a reader's session over the certificates it caches.
func (h handler) Watch(ctx context.Context, _ *connect.Request[protocolcachev1.WatchRequest], stream *connect.ServerStream[protocolcachev1.WatchEvent]) error {
	return h.s.watches.Watch(ctx, stream)
}

// Forget releases entries a reader no longer caches.
func (h handler) Forget(_ context.Context, req *connect.Request[protocolcachev1.ForgetRequest]) (*connect.Response[protocolcachev1.ForgetResponse], error) {
	return connect.NewResponse(h.s.watches.Forget(req.Msg)), nil
}

// audit writes one line per certificate key handed out, naming the caller the
// transport authenticated; a call in this process is "local".
func audit(ctx context.Context, name string, err error) {
	caller := "local"
	if id, perr := rpc.RemotePeer(ctx); perr == nil {
		caller = id.String()
	}
	if err != nil {
		auditLog.Infof("caller=%s verb=obtain name=%q outcome=denied error=%q", caller, name, err)
		return
	}
	auditLog.Infof("caller=%s verb=obtain name=%q outcome=ok", caller, name)
}

// auditUpload writes one line per certificate key handed to cm to keep.
func auditUpload(ctx context.Context, name string, err error) {
	caller := "local"
	if id, perr := rpc.RemotePeer(ctx); perr == nil {
		caller = id.String()
	}
	if err != nil {
		auditLog.Infof("caller=%s verb=upload name=%q outcome=refused error=%q", caller, name, err)
		return
	}
	auditLog.Infof("caller=%s verb=upload name=%q outcome=ok", caller, name)
}

func wire(err error) error {
	switch {
	case errors.Is(err, ErrNotKept), errors.Is(err, cmclient.ErrNotAssigned), errors.Is(err, cmclient.ErrNoAnswer):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, cmclient.ErrNotZone), errors.Is(err, ErrBadClaim), errors.Is(err, cmclient.ErrBadDeployment),
		errors.Is(err, cmclient.ErrBadCertificate), errors.Is(err, cmclient.ErrUnfit):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, cmclient.ErrUnproven):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, cmclient.ErrDisabled):
		return connect.NewError(connect.CodeUnimplemented, err)
	}
	return connect.NewError(connect.CodeUnavailable, err)
}
