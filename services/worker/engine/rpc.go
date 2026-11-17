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
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/services/manifests"

	"github.com/taubyte/tau/pkg/proto/codec"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
)

// Answers is what the worker's protocol answers: the engine, or a worker a test stands
// up in its place (services/worker/workertest), behind the one wire both speak.
type Answers interface {
	Invoke(ctx context.Context, t Target, req *invoke.Request) (*invoke.Response, error)
	Transform(ctx context.Context, t Target, req *invoke.Request) (*invoke.Outcome, error)
	Route(ctx context.Context, t Target, req *invoke.Request) (*invoke.Routing, error)
	Direct(ctx context.Context, t Target, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error)
	Shape(ctx context.Context, t Target, s *invoke.Stream) (*invoke.Shaping, error)
	Lookup(ctx context.Context, t Target, q invoke.Question) (*invoke.Resolution, error)
	Conn(ctx context.Context, t Target, port string) (net.Conn, error)
}

var _ Answers = (*Service)(nil)

// Admits is what a worker answering admission adds to its protocol: who may attach to
// one instance of a store, and what a route's guard lets a request do. The worker
// service answers it beside its engine; an engine on its own does not.
type Admits interface {
	AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error
	AdmitRequest(ctx context.Context, at Target, req *invoke.Request) (*invoke.Admission, error)
}

// ErrNoAdmission is a worker that answers no admission.
var ErrNoAdmission = errors.New("worker: this worker answers no admission")

// Crons is what a worker that lists its region's crons adds to its protocol: every
// cron in the deployments placed there. The worker service answers it.
type Crons interface {
	Crons(ctx context.Context) ([]Schedule, error)
}

// ErrNoCrons is a worker that lists no crons.
var ErrNoCrons = errors.New("worker: this worker lists no crons")

// Files is what a worker serving a package's files adds to its protocol: the answer
// to one request out of the files the package's build made, served as a route says.
// The worker service answers it.
type Files interface {
	Files(ctx context.Context, at Target, serving site.Serving, method, path string) (*invoke.Response, error)
}

// ErrNoFiles is a worker that serves no package's files.
var ErrNoFiles = errors.New("worker: this worker serves no package's files")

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
			Headers: fromWire(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, wire(err)
	}

	return connect.NewResponse(&workerv1.InvokeResponse{
		Status:  int32(res.Status),
		Headers: toWire(res.Headers),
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
			Headers: fromWire(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, wire(err)
	}

	switch {
	case out.Answer != nil:
		return connect.NewResponse(&workerv1.TransformResponse{
			Outcome: &workerv1.TransformResponse_Answer{Answer: &workerv1.InvokeResponse{
				Status:  int32(out.Answer.Status),
				Headers: toWire(out.Answer.Headers),
				Body:    out.Answer.Body,
			}},
		}), nil

	case out.Forward != nil:
		return connect.NewResponse(&workerv1.TransformResponse{
			Outcome: &workerv1.TransformResponse_Forward{Forward: &workerv1.ForwardedRequest{
				Method:  out.Forward.Method,
				Path:    out.Forward.Path,
				Headers: toWire(out.Forward.Headers),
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
			Headers: fromWire(req.Msg.GetHeaders()),
			Body:    req.Msg.GetBody(),
		})
	if err != nil {
		return nil, wire(err)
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
				Headers: toWire(out.Answer.Headers),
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

	out, err := h.s.Direct(ctx, targetOf(t), connectionOf(req.Msg.GetConnection()), req.Msg.GetPeeked())
	if err != nil {
		return nil, wire(err)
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

func (h *handler) Shape(ctx context.Context, req *connect.Request[workerv1.ShapeRequest]) (*connect.Response[workerv1.ShapeResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}

	way := invoke.Inbound
	if req.Msg.GetWay() == workerv1.ShapeRequest_DIRECTION_OUTBOUND {
		way = invoke.Outbound
	}

	out, err := h.s.Shape(ctx, targetOf(t), &invoke.Stream{
		Conn:  connectionOf(req.Msg.GetConnection()),
		Way:   way,
		State: req.Msg.GetState(),
		Chunk: req.Msg.GetChunk(),
		Last:  req.Msg.GetLast(),
	})
	if err != nil {
		return nil, wire(err)
	}

	switch {
	case out.Pass != nil:
		return connect.NewResponse(&workerv1.ShapeResponse{
			Verdict: &workerv1.ShapeResponse_Pass{Pass: &workerv1.Shaped{
				Out: out.Pass.Out, State: out.Pass.State,
			}},
		}), nil

	case out.Refused != "":
		return connect.NewResponse(&workerv1.ShapeResponse{
			Verdict: &workerv1.ShapeResponse_Close{Close: out.Refused},
		}), nil
	}

	return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
}

func (h *handler) Lookup(ctx context.Context, req *connect.Request[workerv1.LookupRequest]) (*connect.Response[workerv1.LookupResponse], error) {
	t := req.Msg.GetTarget()
	if t == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, ErrNoTarget)
	}
	out, err := h.s.Lookup(ctx, targetOf(t), invoke.Question{Name: req.Msg.GetName(), Type: req.Msg.GetType()})
	if err != nil {
		return nil, wire(err)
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
		return nil, wire(err)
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
	out, err := a.AdmitRequest(ctx, targetOf(t), &invoke.Request{
		Method: req.Msg.GetMethod(), Path: req.Msg.GetPath(), Headers: fromWire(req.Msg.GetHeaders()), Body: req.Msg.GetBody(),
	})
	if err != nil {
		return nil, wire(err)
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
	res, err := f.Files(ctx, targetOf(t), serving, req.Msg.GetMethod(), req.Msg.GetPath())
	if err != nil {
		return nil, wire(err)
	}
	if res == nil {
		return nil, connect.NewError(connect.CodeInternal, ErrNoOutcome)
	}
	return connect.NewResponse(&workerv1.InvokeResponse{Status: int32(res.Status), Headers: toWire(res.Headers), Body: res.Body}), nil
}

func (h *handler) Crons(ctx context.Context, _ *connect.Request[workerv1.CronsRequest]) (*connect.Response[workerv1.CronsResponse], error) {
	c, ok := h.s.(Crons)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrNoCrons)
	}
	crons, err := c.Crons(ctx)
	if err != nil {
		return nil, wire(err)
	}
	out := &workerv1.CronsResponse{}
	for _, s := range crons {
		out.Crons = append(out.Crons, cronWire(s))
	}
	return connect.NewResponse(out), nil
}

// targetOf and connectionOf lift the two records every proxy call carries.
func targetOf(t *workerv1.Target) Target {
	return Target{
		Project:     t.GetProject(),
		Environment: t.GetEnvironment(),
		Scope:       t.GetScope(),
		Kind:        t.GetKind(),
		Name:        t.GetName(),
	}
}

func connectionOf(c *workerv1.Connection) *invoke.Connection {
	return &invoke.Connection{
		Source:     c.GetSource(),
		Host:       c.GetHost(),
		Protocol:   c.GetProtocol(),
		Transport:  c.GetTransport(),
		ServerName: c.GetServerName(),
	}
}

func fromWire(in map[string]*workerv1.Headers) map[string][]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string][]string, len(in))
	for name, v := range in {
		out[name] = v.GetValues()
	}
	return out
}

func toWire(in map[string][]string) map[string]*workerv1.Headers {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*workerv1.Headers, len(in))
	held := make([]workerv1.Headers, len(in))
	i := 0
	for name, values := range in {
		held[i].Values = values
		out[name] = &held[i]
		i++
	}
	return out
}

// wire is the one code table. A target naming nothing is the caller's mistake (no
// other node answers differently); an unreachable manifests or a pool at capacity is
// this node's problem. A caller must tell them apart to neither retry a typo forever
// nor give up on a blip.
func wire(err error) error {
	switch {
	case errors.Is(err, ErrNoTarget):
		return connect.NewError(connect.CodeInvalidArgument, err)

	case errors.Is(err, manifests.ErrNotPublished),
		errors.Is(err, manifests.ErrNoObject),
		errors.Is(err, specs.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)

	// A deployment missing a piece (tier or artifact); another node will not fix it.
	case errors.Is(err, ErrNoRuntime),
		errors.Is(err, ErrAmbiguous),
		errors.Is(err, ErrNoArtifact),
		errors.Is(err, invoke.ErrNoRuntime):
		return connect.NewError(connect.CodeFailedPrecondition, err)

	case errors.Is(err, invoke.ErrAtCapacity):
		return connect.NewError(connect.CodeResourceExhausted, err)

	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, err)

	// A malformed pointer or object says the store is broken, not the deployment.
	case errors.Is(err, manifests.ErrMalformedPointer),
		errors.Is(err, specs.ErrBadIndex),
		errors.Is(err, specs.ErrNoObject),
		errors.Is(err, specs.ErrNoID):
		return connect.NewError(connect.CodeDataLoss, err)

	default:
		return connect.NewError(connect.CodeUnavailable, err)
	}
}
