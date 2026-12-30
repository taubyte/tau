package engine

import (
	"context"
	"net"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	worker "github.com/taubyte/tau/services/worker/client"
)

// named is the worker's client as a caller uses it that placement told to call the
// one worker these tests run: each call names that worker.
type named struct {
	*worker.Client
	at libp2ppeer.ID
}

func (n *named) to(c worker.Callee) worker.Placed {
	return worker.Placed{Address: c.Address, Workers: []libp2ppeer.ID{n.at}}
}

func (n *named) Invoke(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Response, error) {
	return n.Client.Invoke(ctx, n.to(at), req)
}

func (n *named) Transform(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Outcome, error) {
	return n.Client.Transform(ctx, n.to(at), req)
}

func (n *named) Route(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Routing, error) {
	return n.Client.Route(ctx, n.to(at), req)
}

func (n *named) Direct(ctx context.Context, at worker.Callee, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	return n.Client.Direct(ctx, n.to(at), conn, peeked)
}

func (n *named) Authorize(ctx context.Context, at worker.Callee, conn *invoke.Connection) (*invoke.Verdict, error) {
	return n.Client.Authorize(ctx, n.to(at), conn)
}

func (n *named) Lookup(ctx context.Context, at worker.Callee, q invoke.Question) (*invoke.Resolution, error) {
	return n.Client.Lookup(ctx, n.to(at), q)
}

func (n *named) Conn(ctx context.Context, at worker.Callee, port string) (net.Conn, error) {
	return n.Client.Conn(ctx, n.to(at), port)
}

func (n *named) AdmitRequest(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Admission, error) {
	return n.Client.AdmitRequest(ctx, n.to(at), req)
}

func (n *named) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	project, environment, _ := specs.SplitHandle(handle)
	to := n.to(worker.Callee{Address: specs.Address{Project: project, Environment: environment}})
	return n.Client.AdmitInstance(ctx, to, handle, settings, instance)
}

func (n *named) Files(ctx context.Context, at worker.Callee, serving site.Serving, method, path string) (*invoke.Response, error) {
	return n.Client.Files(ctx, n.to(at), serving, method, path)
}
