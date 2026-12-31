package client_test

import (
	"context"
	"errors"
	"net"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	placements "github.com/taubyte/tau/services/placement/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// asking is the workers as a gateway reaches them: it asks placement, through its own
// placement client, which workers are placed for what it calls, and calls those. A
// placement it could not ask, or whose answer was lost, asked no worker, and is asked
// again as a gateway's client sends again the 503 it answers, unless once says to
// hand that failure back.
type asking struct {
	*worker.Client
	advice *placements.Client
	once   bool
}

func (a *asking) to(ctx context.Context, at worker.Callee) (worker.Placed, error) {
	var (
		ids []libp2ppeer.ID
		err error
	)
	rpc.Retry{}.Do(ctx, func() error {
		ids, err = a.advice.Workers(ctx, at.Handle, at.Project, at.Environment)
		if !a.once && (errors.Is(err, placements.ErrUnreachable) || rpc.Lost(err)) {
			return err
		}
		return nil
	})
	return worker.Placed{Address: at.Address, Workers: ids}, err
}

func (a *asking) Close() error {
	a.advice.Close()
	return a.Client.Close()
}

func (a *asking) Invoke(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Response, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Invoke(ctx, to, req)
}

func (a *asking) Transform(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Outcome, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Transform(ctx, to, req)
}

func (a *asking) Route(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Routing, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Route(ctx, to, req)
}

func (a *asking) Direct(ctx context.Context, at worker.Callee, conn *invoke.Connection, peeked []byte) (*invoke.Direction, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Direct(ctx, to, conn, peeked)
}

func (a *asking) Authorize(ctx context.Context, at worker.Callee, conn *invoke.Connection) (*invoke.Verdict, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Authorize(ctx, to, conn)
}

func (a *asking) AdmitInstance(ctx context.Context, handle string, settings map[string]string, instance string) error {
	project, environment, _ := specs.SplitHandle(handle)
	to, err := a.to(ctx, worker.Callee{Address: specs.Address{Project: project, Environment: environment}})
	if err != nil {
		return err
	}
	return a.Client.AdmitInstance(ctx, to, handle, settings, instance)
}

func (a *asking) AdmitRequest(ctx context.Context, at worker.Callee, req *invoke.Request) (*invoke.Admission, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.AdmitRequest(ctx, to, req)
}

func (a *asking) Files(ctx context.Context, at worker.Callee, serving site.Serving, method, path string) (*invoke.Response, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Files(ctx, to, serving, method, path)
}

func (a *asking) Lookup(ctx context.Context, at worker.Callee, q invoke.Question) (*invoke.Resolution, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Lookup(ctx, to, q)
}

func (a *asking) Conn(ctx context.Context, at worker.Callee, port string) (net.Conn, error) {
	to, err := a.to(ctx, at)
	if err != nil {
		return nil, err
	}
	return a.Client.Conn(ctx, to, port)
}
