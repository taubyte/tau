package client

import (
	"context"
	"fmt"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"

	"github.com/taubyte/tau/pkg/proto/codec"
	workerv1 "github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/worker/v1/workerv1connect"
)

// node is the worker on one peer, the other side of the engine's rpc.go, mapping
// every status back to its sentinel: a caller must tell "this deployment is missing
// a piece" (an answer) from "this node cannot do it now" (a reason to ask another).
type node struct {
	conn *rpc.Client
	svc  workerv1connect.WorkerServiceClient
}

// dial prepares calls to the worker on p. Nothing is dialled until the first call,
// and that call's context governs the dial.
func dial(n service.Network, p libp2ppeer.ID) (*node, error) {
	conn, err := rpc.NewClient(n.Peer().Host(), p, Protocol)
	if err != nil {
		return nil, fmt.Errorf("worker: dialling %s: %w", p, err)
	}
	return &node{conn: conn, svc: workerv1connect.NewWorkerServiceClient(conn.HTTP(), conn.URL(), codec.Option())}, nil
}

func (c *node) Close() { c.conn.Close() }

// Invoke runs one request against one resource.
func (c *node) Invoke(ctx context.Context, t specs.Address, req *invoke.Request) (*invoke.Response, error) {
	if req == nil {
		req = &invoke.Request{}
	}

	res, err := c.svc.Invoke(ctx, connect.NewRequest(&workerv1.InvokeRequest{
		Target: &workerv1.Target{
			Project: t.Project, Environment: t.Environment,
			Scope: t.Scope, Kind: t.Kind, Name: t.Name,
		},
		Method:  req.Method,
		Path:    req.Path,
		Headers: HeadersWire(req.Headers),
		Body:    req.Body,
	}))
	if err != nil {
		return nil, Unwire(err)
	}

	return &invoke.Response{
		Status:  int(res.Msg.GetStatus()),
		Headers: HeadersOf(res.Msg.GetHeaders()),
		Body:    res.Msg.GetBody(),
	}, nil
}

// Transform runs one request through a transformer on whichever node holds the
// deployment, and answers with what it decided.
func (c *node) Transform(ctx context.Context, t specs.Address, req *invoke.Request) (*invoke.Outcome, error) {
	if req == nil {
		req = &invoke.Request{}
	}

	res, err := c.svc.Transform(ctx, connect.NewRequest(&workerv1.TransformRequest{
		Target: &workerv1.Target{
			Project: t.Project, Environment: t.Environment,
			Scope: t.Scope, Kind: t.Kind, Name: t.Name,
		},
		Method:  req.Method,
		Path:    req.Path,
		Headers: HeadersWire(req.Headers),
		Body:    req.Body,
	}))
	if err != nil {
		return nil, Unwire(err)
	}

	switch out := res.Msg.GetOutcome().(type) {
	case *workerv1.TransformResponse_Answer:
		return &invoke.Outcome{Answer: &invoke.Response{
			Status:  int(out.Answer.GetStatus()),
			Headers: HeadersOf(out.Answer.GetHeaders()),
			Body:    out.Answer.GetBody(),
		}}, nil

	case *workerv1.TransformResponse_Forward:
		return &invoke.Outcome{Forward: &invoke.Request{
			Method:  out.Forward.GetMethod(),
			Path:    out.Forward.GetPath(),
			Headers: HeadersOf(out.Forward.GetHeaders()),
			Body:    out.Forward.GetBody(),
		}}, nil
	}

	return nil, ErrNoOutcome
}

// Route asks a router, on whichever node holds the deployment, where one
// request should go.
func (c *node) Route(ctx context.Context, t specs.Address, req *invoke.Request) (*invoke.Routing, error) {
	if req == nil {
		req = &invoke.Request{}
	}

	res, err := c.svc.Route(ctx, connect.NewRequest(&workerv1.RouteRequest{
		Target: &workerv1.Target{
			Project: t.Project, Environment: t.Environment,
			Scope: t.Scope, Kind: t.Kind, Name: t.Name,
		},
		Method:  req.Method,
		Path:    req.Path,
		Headers: HeadersWire(req.Headers),
		Body:    req.Body,
	}))
	if err != nil {
		return nil, Unwire(err)
	}

	switch d := res.Msg.GetDecision().(type) {
	case *workerv1.RouteResponse_To:
		return &invoke.Routing{To: &invoke.Destination{
			Kind: d.To.GetKind(), Namespace: d.To.GetNamespace(), Name: d.To.GetName(),
		}}, nil

	case *workerv1.RouteResponse_Answer:
		return &invoke.Routing{Answer: &invoke.Response{
			Status:  int(d.Answer.GetStatus()),
			Headers: HeadersOf(d.Answer.GetHeaders()),
			Body:    d.Answer.GetBody(),
		}}, nil

	case *workerv1.RouteResponse_None:
		return &invoke.Routing{None: d.None}, nil
	}

	return nil, ErrNoOutcome
}

// Direct asks a proxy router, on whichever node holds the deployment, where one
// connection should go.
func (c *node) Direct(ctx context.Context, t specs.Address, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	res, err := c.svc.Direct(ctx, connect.NewRequest(&workerv1.DirectRequest{
		Target:     TargetWire(t),
		Connection: ConnectionWire(conn),
		Peeked:     peeked,
	}))
	if err != nil {
		return nil, Unwire(err)
	}

	switch d := res.Msg.GetDecision().(type) {
	case *workerv1.DirectResponse_To:
		return &invoke.Direction{To: &invoke.Endpoint{
			Kind: d.To.GetKind(), Namespace: d.To.GetNamespace(), Name: d.To.GetName(), Port: d.To.GetPort(),
		}}, nil

	case *workerv1.DirectResponse_More:
		return &invoke.Direction{More: d.More}, nil

	case *workerv1.DirectResponse_Refuse:
		return &invoke.Direction{Refused: d.Refuse}, nil
	}

	return nil, ErrNoOutcome
}

// Authorize asks a proxy authorizer whether one connection may be carried, on
// whichever node holds the deployment.
func (c *node) Authorize(ctx context.Context, t specs.Address, conn *invoke.Connection) (*invoke.Verdict, error) {
	res, err := c.svc.Authorize(ctx, connect.NewRequest(&workerv1.AuthorizeRequest{
		Target:     TargetWire(t),
		Connection: ConnectionWire(conn),
	}))
	if err != nil {
		return nil, Unwire(err)
	}

	switch v := res.Msg.GetVerdict().(type) {
	case *workerv1.AuthorizeResponse_Allow:
		return &invoke.Verdict{}, nil
	case *workerv1.AuthorizeResponse_Refuse:
		return &invoke.Verdict{Refused: v.Refuse}, nil
	}
	return nil, ErrNoOutcome
}

// Lookup asks a zone's resolver on that node about one name.
func (c *node) Lookup(ctx context.Context, t specs.Address, q invoke.Question) (*invoke.Resolution, error) {
	res, err := c.svc.Lookup(ctx, connect.NewRequest(&workerv1.LookupRequest{Target: TargetWire(t), Name: q.Name, Type: q.Type}))
	if err != nil {
		return nil, Unwire(err)
	}
	return &invoke.Resolution{Exists: res.Msg.GetExists(), Records: res.Msg.GetRecords()}, nil
}

// AdmitInstance asks that node's worker whether a caller may attach to one instance of
// the store at handle.
func (c *node) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	_, err := c.svc.AdmitInstance(ctx, connect.NewRequest(&workerv1.AdmitInstanceRequest{Handle: handle, Settings: settings, Instance: instance}))
	return Unwire(err)
}

// AdmitRequest asks that node's worker what the guard at at lets req do.
func (c *node) AdmitRequest(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Admission, error) {
	if req == nil {
		req = &invoke.Request{}
	}
	res, err := c.svc.AdmitRequest(ctx, connect.NewRequest(&workerv1.AdmitRequestRequest{
		Target: TargetWire(at), Method: req.Method, Path: req.Path, Headers: HeadersWire(req.Headers), Body: req.Body,
	}))
	if err != nil {
		return nil, Unwire(err)
	}
	return &invoke.Admission{Granted: res.Msg.GetGranted(), Denied: res.Msg.GetDenied()}, nil
}

// Files is the answer to one request out of the files a package's build made, served
// as a route says.
func (c *node) Files(ctx context.Context, at specs.Address, serving site.Serving, method, path string) (*invoke.Response, error) {
	res, err := c.svc.Files(ctx, connect.NewRequest(&workerv1.FilesRequest{
		Target: TargetWire(at), Method: method, Path: path,
		Mode: serving.Mode, Index: serving.Index, NotFound: serving.NotFound,
	}))
	if err != nil {
		return nil, Unwire(err)
	}
	return &invoke.Response{Status: int(res.Msg.GetStatus()), Headers: HeadersOf(res.Msg.GetHeaders()), Body: res.Msg.GetBody()}, nil
}

// Crons is every cron in the deployments placed in that node's region.
func (c *node) Crons(ctx context.Context) ([]Schedule, error) {
	res, err := c.svc.Crons(ctx, connect.NewRequest(&workerv1.CronsRequest{}))
	if err != nil {
		return nil, Unwire(err)
	}
	out := make([]Schedule, 0, len(res.Msg.GetCrons()))
	for _, w := range res.Msg.GetCrons() {
		out = append(out, CronOf(w))
	}
	return out, nil
}
