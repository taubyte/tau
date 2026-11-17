package dream

import (
	"context"
	"errors"
	"net"
	"net/http"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	dreamv1 "github.com/taubyte/tau/pkg/proto/gen/tau/dream/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/dream/v1/dreamv1connect"
)

// rpc.go is DreamService (pkg/proto/tau/dream/v1): the cloud's Go methods, for a
// tool outside its process.

// served is the DreamService a cloud answers on, closed with it.
type served struct {
	listener net.Listener
	server   *http.Server
}

// serve answers DreamService for u on addr.
func (u *Cloud) serve(addr string) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle(dreamv1connect.NewDreamServiceHandler(handler{u}, codec.Option()))
	s := &served{listener: l, server: &http.Server{Handler: mux}}
	go s.server.Serve(l)
	u.rpc = s
	return nil
}

func (s *served) Close() error { return s.server.Close() }

// Addr is where this cloud answers DreamService, nil when its Config named no
// Listen.
func (u *Cloud) Addr() net.Addr {
	if u.rpc == nil {
		return nil
	}
	return u.rpc.listener.Addr()
}

type handler struct{ u *Cloud }

var _ dreamv1connect.DreamServiceHandler = handler{}

func (h handler) Commit(_ context.Context, req *connect.Request[dreamv1.CommitRequest]) (*connect.Response[dreamv1.Push], error) {
	m := req.Msg
	commit, err := h.u.Commit(m.GetRepository(), m.GetBranch(), m.GetDir())
	if err != nil {
		return nil, refused(err)
	}
	return connect.NewResponse(&dreamv1.Push{Repository: m.GetRepository(), Ref: "refs/heads/" + m.GetBranch(), Commit: commit}), nil
}

func (h handler) Upload(_ context.Context, req *connect.Request[dreamv1.UploadRequest]) (*connect.Response[dreamv1.Push], error) {
	m := req.Msg
	p, err := h.u.Upload(m.GetRepository(), m.GetBranch(), m.GetDir(), m.GetBuilt())
	if err != nil {
		return nil, refused(err)
	}
	return connect.NewResponse(&dreamv1.Push{Repository: p.Repository, Ref: p.Ref, Commit: p.Commit}), nil
}

func (h handler) Import(ctx context.Context, req *connect.Request[dreamv1.ImportRequest]) (*connect.Response[dreamv1.Imported], error) {
	m := req.Msg
	project, err := h.u.Import(ctx, m.GetName(), m.GetConfig(), m.GetCode()...)
	if err != nil {
		return nil, refused(err)
	}
	return connect.NewResponse(&dreamv1.Imported{Project: project}), nil
}

func (h handler) Build(ctx context.Context, req *connect.Request[dreamv1.Push]) (*connect.Response[dreamv1.Built], error) {
	m := req.Msg
	outs, err := h.u.Build(ctx, Push{Repository: m.GetRepository(), Ref: m.GetRef(), Commit: m.GetCommit()})
	if err != nil {
		return nil, refused(err)
	}
	built := &dreamv1.Built{}
	for _, out := range outs {
		built.Outcomes = append(built.Outcomes, &dreamv1.Outcome{ProjectId: out.Project, Plan: out.Plan, Environments: out.Environments})
	}
	return connect.NewResponse(built), nil
}

// refused keeps a code the cloud's services said, and is a request the cloud
// could not do anything with otherwise.
func refused(err error) error {
	var coded *connect.Error
	if errors.As(err, &coded) {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err)
}
