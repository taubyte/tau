// Package builder is the private service that builds, N of them: it holds no state and
// runs what plm hands it. A builder serves its own protocol (builder.proto) on
// /tau/builder/v1 over p2p and faces nothing else; plm finds builders by that
// protocol through p2p discovery and hands each one run at a time. A run's log lives here until plm
// seals it, and plm proxies a follower to it.
package builder

import (
	"context"
	"errors"
	"io"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
	registry "github.com/taubyte/tau/services/registry/client"
	storage "github.com/taubyte/tau/services/storage/client"
)

// Assets is where a builder keeps what a job made: its logs in the storage service,
// what it built in the registry.
type Assets interface {
	Put(ctx context.Context, at storage.Address, name string, o storage.Object, content io.Reader) (storage.Version, error)
	Keep(ctx context.Context, id registry.Identity, limits registry.Limits, content io.Reader) (registry.Kept, error)
	KeepTree(ctx context.Context, id registry.Identity, limits registry.Limits, archive io.Reader) (registry.Kept, error)
}

// kept is the two services a builder keeps what a job made in.
type kept struct {
	logs      *storage.Client
	artifacts *registry.Client
}

func (k kept) Put(ctx context.Context, at storage.Address, name string, o storage.Object, content io.Reader) (storage.Version, error) {
	return k.logs.Put(ctx, at, name, o, content)
}

func (k kept) Keep(ctx context.Context, id registry.Identity, limits registry.Limits, content io.Reader) (registry.Kept, error) {
	return k.artifacts.Keep(ctx, id, limits, content)
}

func (k kept) KeepTree(ctx context.Context, id registry.Identity, limits registry.Limits, archive io.Reader) (registry.Kept, error) {
	return k.artifacts.KeepTree(ctx, id, limits, archive)
}

func (k kept) Close() error { return errors.Join(k.logs.Close(), k.artifacts.Close()) }

// New makes the builder on its node, refusing a section it cannot build with.
func New(h service.Host) (service.Service, error) {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return nil, err
	}
	runs, err := Open(h, cfg)
	if err != nil {
		return nil, err
	}
	return &server{h: h, Runs: runs}, nil
}

// server is the builder service: its runs, served on BuilderProtocol, and reached as
// a builderclient.Builder by a plm beside it on the same instance, which does not dial itself.
type server struct {
	*Runs
	h      service.Host
	listen *rpc.Server
}

var _ builderclient.Builder = (*server)(nil)

func (s *server) Descriptor() service.Descriptor { return builderclient.Descriptor }

// Start serves the builder's runs on BuilderProtocol.
func (s *server) Start(ctx context.Context) error {
	if s.listen != nil {
		return errors.New("builder: already started")
	}
	listen, err := rpc.Listen(ctx, s.h.Peer().Host(), builderclient.Protocol, Handler(s.Runs))
	if err != nil {
		return err
	}
	s.listen = listen
	s.h.Serve(builderclient.Protocol, s)
	return nil
}

// Close stops serving, abandoning the run in hand: its claim lapses and plm hands
// it to another builder.
func (s *server) Close() error {
	var errs []error
	if s.listen != nil {
		errs = append(errs, s.listen.Close())
	}
	if s.Runs != nil {
		errs = append(errs, s.Runs.Close())
	}
	return errors.Join(errs...)
}

// maxRequest bounds one request a builder reads.
const maxRequest = 1 << 20

// Handler is runs served as builder.proto.
func Handler(runs builderclient.Builder) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(handler{runs}, connect.WithReadMaxBytes(maxRequest), codec.Option()))
	return mux
}

type handler struct{ runs builderclient.Builder }

var _ builderv1connect.BuilderServiceHandler = handler{}

func (h handler) Plan(ctx context.Context, req *connect.Request[builderv1.Work]) (*connect.Response[builderv1.Planned], error) {
	out, err := h.runs.Plan(ctx, builderclient.WorkOf(req.Msg))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (h handler) Build(ctx context.Context, req *connect.Request[builderv1.Work]) (*connect.Response[builderv1.Built], error) {
	out, err := h.runs.Build(ctx, builderclient.WorkOf(req.Msg))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (h handler) Cancel(ctx context.Context, req *connect.Request[builderv1.Run]) (*connect.Response[plmv1.Empty], error) {
	if err := h.runs.Cancel(ctx, req.Msg); err != nil {
		return nil, err
	}
	return connect.NewResponse(&plmv1.Empty{}), nil
}

func (h handler) Seal(ctx context.Context, req *connect.Request[builderv1.Sealing]) (*connect.Response[builderv1.Sealed], error) {
	out, err := h.runs.Seal(ctx, req.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(out), nil
}

func (h handler) Follow(ctx context.Context, req *connect.Request[plmv1.FollowRequest], stream *connect.ServerStream[plmv1.Job_Event]) error {
	events, err := h.runs.Follow(ctx, req.Msg)
	if err != nil {
		return err
	}
	defer events.Close()
	for {
		ev, err := events.Receive()
		if errors.Is(err, io.EOF) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return connect.NewError(connect.CodeUnavailable, err)
		}
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
}
