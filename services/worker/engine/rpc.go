package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"connectrpc.com/connect"

	"github.com/libp2p/go-libp2p/core/host"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/services/worker/client"

	"github.com/taubyte/tau/pkg/proto/codec"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
)

var _ Answers = (*Service)(nil)

// Serving is a worker answering its protocol on a host: its calls and its workloads'
// streams, until Close.
type Serving struct {
	server  *rpc.Server
	streams net.Listener
}

// Serve answers the worker's protocol on h with a.
func Serve(ctx context.Context, h host.Host, a Answers, opts ...rpc.ServerOption) (*Serving, error) {
	mux := http.NewServeMux()
	mux.Handle(workerv1connect.NewWorkerServiceHandler(&handler{a}, codec.Option()))
	server, err := rpc.Listen(ctx, h, Protocol, mux, opts...)
	if err != nil {
		return nil, fmt.Errorf("worker: listen on %s: %w", Protocol, err)
	}
	streams, err := serveStreams(ctx, h, a)
	if err != nil {
		return nil, errors.Join(err, server.Close())
	}
	return &Serving{server: server, streams: streams}, nil
}

// Close stops answering.
func (s *Serving) Close() error {
	return errors.Join(s.server.Close(), s.streams.Close())
}

type handler struct{ s Answers }

var _ workerv1connect.WorkerServiceHandler = (*handler)(nil)

func (h *handler) Invoke(ctx context.Context, req *connect.Request[workerv1.InvokeRequest]) (*connect.Response[workerv1.InvokeResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	res, err := h.s.Invoke(ctx,
		Target{
			Project:     t.GetProject(),
			Environment: t.GetEnvironment(),
			Scope:       t.GetScope(),
			Kind:        t.GetKind(),
			Name:        t.GetName(),
		},
		&invoke.Request{
			Method:  req.Msg.GetMethod(),
			Path:    req.Msg.GetPath(),
			Headers: client.HeadersOf(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, client.Wire(err)
	}

	return connect.NewResponse(&workerv1.InvokeResponse{
		Status:  int32(res.Status),
		Headers: client.HeadersWire(res.Headers),
		Body:    res.Body,
	}), nil
}

func (h *handler) Transform(ctx context.Context, req *connect.Request[workerv1.TransformRequest]) (*connect.Response[workerv1.TransformResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	out, err := h.s.Transform(ctx,
		Target{
			Project:     t.GetProject(),
			Environment: t.GetEnvironment(),
			Scope:       t.GetScope(),
			Kind:        t.GetKind(),
			Name:        t.GetName(),
		},
		&invoke.Request{
			Method:  req.Msg.GetMethod(),
			Path:    req.Msg.GetPath(),
			Headers: client.HeadersOf(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, client.Wire(err)
	}

	switch {
	case out.Answer != nil:
		return connect.NewResponse(&workerv1.TransformResponse{
			Outcome: &workerv1.TransformResponse_Answer{Answer: &workerv1.InvokeResponse{
				Status:  int32(out.Answer.Status),
				Headers: client.HeadersWire(out.Answer.Headers),
				Body:    out.Answer.Body,
			}},
		}), nil

	case out.Forward != nil:
		return connect.NewResponse(&workerv1.TransformResponse{
			Outcome: &workerv1.TransformResponse_Forward{Forward: &workerv1.ForwardedRequest{
				Method:  out.Forward.Method,
				Path:    out.Forward.Path,
				Headers: client.HeadersWire(out.Forward.Headers),
				Body:    out.Forward.Body,
			}},
		}), nil
	}

	// An unset oneof is a malformed answer, not a default.
	return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
}

func (h *handler) Route(ctx context.Context, req *connect.Request[workerv1.RouteRequest]) (*connect.Response[workerv1.RouteResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	out, err := h.s.Route(ctx,
		Target{
			Project:     t.GetProject(),
			Environment: t.GetEnvironment(),
			Scope:       t.GetScope(),
			Kind:        t.GetKind(),
			Name:        t.GetName(),
		},
		&invoke.Request{
			Method:  req.Msg.GetMethod(),
			Path:    req.Msg.GetPath(),
			Headers: client.HeadersOf(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, client.Wire(err)
	}

	switch {
	case out.To != nil:
		return connect.NewResponse(&workerv1.RouteResponse{
			Decision: &workerv1.RouteResponse_To{To: &workerv1.Destination{
				Kind: out.To.Kind, Namespace: out.To.Namespace, Name: out.To.Name,
			}},
		}), nil

	case out.Answer != nil:
		return connect.NewResponse(&workerv1.RouteResponse{
			Decision: &workerv1.RouteResponse_Answer{Answer: &workerv1.InvokeResponse{
				Status:  int32(out.Answer.Status),
				Headers: client.HeadersWire(out.Answer.Headers),
				Body:    out.Answer.Body,
			}},
		}), nil

	case out.None != "":
		return connect.NewResponse(&workerv1.RouteResponse{
			Decision: &workerv1.RouteResponse_None{None: out.None},
		}), nil
	}

	return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
}

func (h *handler) Direct(ctx context.Context, req *connect.Request[workerv1.DirectRequest]) (*connect.Response[workerv1.DirectResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	out, err := h.s.Direct(ctx, client.TargetOf(t), client.ConnectionOf(req.Msg.GetConnection()), req.Msg.GetPeeked())
	if err != nil {
		return nil, client.Wire(err)
	}

	switch {
	case out.To != nil:
		return connect.NewResponse(&workerv1.DirectResponse{
			Decision: &workerv1.DirectResponse_To{To: &workerv1.Endpoint{
				Kind: out.To.Kind, Namespace: out.To.Namespace, Name: out.To.Name, Port: out.To.Port,
			}},
		}), nil

	case out.More > 0:
		return connect.NewResponse(&workerv1.DirectResponse{
			Decision: &workerv1.DirectResponse_More{More: out.More},
		}), nil

	case out.Refused != "":
		return connect.NewResponse(&workerv1.DirectResponse{
			Decision: &workerv1.DirectResponse_Refuse{Refuse: out.Refused},
		}), nil
	}

	return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
}

func (h *handler) Authorize(ctx context.Context, req *connect.Request[workerv1.AuthorizeRequest]) (*connect.Response[workerv1.AuthorizeResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	out, err := h.s.Authorize(ctx, client.TargetOf(t), client.ConnectionOf(req.Msg.GetConnection()))
	if err != nil {
		return nil, client.Wire(err)
	}
	if out == nil {
		return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
	}
	if out.Refused != "" {
		return connect.NewResponse(&workerv1.AuthorizeResponse{
			Verdict: &workerv1.AuthorizeResponse_Refuse{Refuse: out.Refused},
		}), nil
	}
	return connect.NewResponse(&workerv1.AuthorizeResponse{
		Verdict: &workerv1.AuthorizeResponse_Allow{Allow: &workerv1.Allowed{}},
	}), nil
}

func (h *handler) Lookup(ctx context.Context, req *connect.Request[workerv1.LookupRequest]) (*connect.Response[workerv1.LookupResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}
	out, err := h.s.Lookup(ctx, client.TargetOf(t), invoke.Question{Name: req.Msg.GetName(), Type: req.Msg.GetType()})
	if err != nil {
		return nil, client.Wire(err)
	}
	if out == nil {
		return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
	}
	return connect.NewResponse(&workerv1.LookupResponse{Exists: out.Exists, Records: out.Records}), nil
}

func (h *handler) AdmitInstance(ctx context.Context, req *connect.Request[workerv1.AdmitInstanceRequest]) (*connect.Response[workerv1.AdmitInstanceResponse], error) {
	a, ok := h.s.(Admits)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoAdmission)
	}
	if err := a.AdmitInstance(ctx, req.Msg.GetHandle(), req.Msg.GetSettings(), req.Msg.GetInstance()); err != nil {
		return nil, client.Wire(err)
	}
	return connect.NewResponse(&workerv1.AdmitInstanceResponse{}), nil
}

func (h *handler) AdmitRequest(ctx context.Context, req *connect.Request[workerv1.AdmitRequestRequest]) (*connect.Response[workerv1.AdmitRequestResponse], error) {
	a, ok := h.s.(Admits)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoAdmission)
	}
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}
	out, err := a.AdmitRequest(ctx, client.TargetOf(t), &invoke.Request{
		Method: req.Msg.GetMethod(), Path: req.Msg.GetPath(), Headers: client.HeadersOf(req.Msg.GetHeaders()), Body: req.Msg.GetBody(),
	})
	if err != nil {
		return nil, client.Wire(err)
	}
	if out == nil {
		return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
	}
	return connect.NewResponse(&workerv1.AdmitRequestResponse{Granted: out.Granted, Denied: out.Denied}), nil
}

func (h *handler) Files(ctx context.Context, req *connect.Request[workerv1.FilesRequest]) (*connect.Response[workerv1.InvokeResponse], error) {
	f, ok := h.s.(Files)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoFiles)
	}
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}
	serving := site.Serving{Mode: req.Msg.GetMode(), Index: req.Msg.GetIndex(), NotFound: req.Msg.GetNotFound()}
	res, err := f.Files(ctx, client.TargetOf(t), serving, req.Msg.GetMethod(), req.Msg.GetPath())
	if err != nil {
		return nil, client.Wire(err)
	}
	if res == nil {
		return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
	}
	return connect.NewResponse(&workerv1.InvokeResponse{Status: int32(res.Status), Headers: client.HeadersWire(res.Headers), Body: res.Body}), nil
}

func (h *handler) Crons(ctx context.Context, _ *connect.Request[workerv1.CronsRequest]) (*connect.Response[workerv1.CronsResponse], error) {
	c, ok := h.s.(Crons)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoCrons)
	}
	crons, err := c.Crons(ctx)
	if err != nil {
		return nil, client.Wire(err)
	}
	out := &workerv1.CronsResponse{}
	for _, s := range crons {
		out.Crons = append(out.Crons, client.CronWire(s))
	}
	return connect.NewResponse(out), nil
}
