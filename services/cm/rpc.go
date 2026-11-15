package cm

import (
	"context"
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"
	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv2 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v2"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v2/cmv2connect"
)

var (
	auditLog = logging.Logger("tau.cm.audit")
	storeLog = logging.Logger("tau.cm.store")
)

// The headers an Obtain binds with: the watch session it is sent with, and the
// answer's mark that it was bound. An Obtain without them is answered and kept by
// nobody.
const (
	sessionHeader = "Tau-CM-Session"
	boundHeader   = "Tau-CM-Bound"
)

// watchBeat is how often a quiet session says it is there.
const watchBeat = 10 * time.Second

func (s *Store) mount() http.Handler {
	mux := http.NewServeMux()
	s.handle(mux)
	return mux
}

// handle mounts the certificate and domain services on mux.
func (s *Store) handle(mux *http.ServeMux) {
	mux.Handle(cmv2connect.NewCertificateServiceHandler(handler{s}, codec.Option()))
	mux.Handle(cmv2connect.NewDomainServiceHandler(handler{s}, codec.Option()))
}

// handler is the generated surface. Its unary methods have the generated client's
// signatures, so a Client on a cm node calls them without a stream.
type handler struct{ s *Store }

var (
	_ cmv2connect.CertificateServiceHandler = handler{}
	_ cmv2connect.DomainServiceHandler      = handler{}
	_ cmv2connect.DomainServiceClient       = handler{}
)

func (h handler) Certificate(ctx context.Context, req *connect.Request[cmv2.CertificateRequest]) (*connect.Response[cmv2.Issued], error) {
	k, err := h.s.newest(ctx, normal(req.Msg.GetName()))
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(k.record), nil
}

// Obtain hands the caller name's newest issuance, ordering one when it must, and
// only then binds the name to the caller's session, so the order that made it tells
// the session nothing. One kept between the two is told at once.
func (h handler) Obtain(ctx context.Context, req *connect.Request[cmv2.ObtainRequest]) (*connect.Response[cmv2.Obtained], error) {
	name, owner, err := h.s.served(req.Msg)
	if err != nil {
		return nil, wire(err)
	}
	k, key, err := h.s.obtain(ctx, name, owner)
	audit(ctx, name, err)
	if err != nil {
		return nil, wire(err)
	}
	handed := k.record.GetKey().GetName()
	res := connect.NewResponse(&cmv2.Obtained{Chain: k.record.GetChain(), Key: key, NotAfter: k.leaf.NotAfter.Unix(), Issuance: handed})
	if id := req.Header().Get(sessionHeader); id != "" && h.s.watches.Bind(id, name) {
		res.Header().Set(boundHeader, "1")
		if h.s.issuanceOf(ctx, name) != handed {
			h.s.watches.Fire(name)
		}
	}
	return res, nil
}

func (h handler) Thumbprint(ctx context.Context, _ *connect.Request[cmv2.Empty]) (*connect.Response[cmv2.AccountThumbprint], error) {
	t, err := h.s.thumbprint(ctx)
	if err != nil {
		return nil, wire(err)
	}
	return connect.NewResponse(&cmv2.AccountThumbprint{Value: t}), nil
}

// Watch opens a session and tells it, until the caller goes, which of the names
// bound to it have a newer issuance.
func (h handler) Watch(ctx context.Context, _ *connect.Request[cmv2.Empty], stream *connect.ServerStream[cmv2.CertificateEvent]) error {
	s, err := h.s.watches.Open()
	if err != nil {
		return wire(err)
	}
	defer h.s.watches.Close(s)
	if err := stream.Send(&cmv2.CertificateEvent{Event: &cmv2.CertificateEvent_Ready{Ready: s.ID}}); err != nil {
		return err
	}
	beat := time.NewTicker(watchBeat)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.Wake():
			for _, name := range s.Take() {
				if err := stream.Send(&cmv2.CertificateEvent{Event: &cmv2.CertificateEvent_Changed{Changed: name}}); err != nil {
					return err
				}
			}
		case <-beat.C:
			if err := stream.Send(&cmv2.CertificateEvent{Event: &cmv2.CertificateEvent_Beat{Beat: true}}); err != nil {
				return err
			}
		}
	}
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

func wire(err error) error {
	switch {
	case errors.Is(err, ErrNotKept):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrNotZone), errors.Is(err, ErrBadClaim):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrUnproven):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, ErrDisabled):
		return connect.NewError(connect.CodeUnimplemented, err)
	}
	return connect.NewError(connect.CodeUnavailable, err)
}
