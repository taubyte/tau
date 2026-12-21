package client

import (
	"context"
	"io"
	"sync"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// Remote is one builder, reached over its protocol: what plm hands a run to.
type Remote struct {
	conn *rpc.Client
	rpc  builderv1connect.BuilderServiceClient
}

var _ Builder = (*Remote)(nil)

// Dial is the builder id is, dialled from h.
func Dial(h host.Host, id peer.ID) (*Remote, error) {
	c, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: c, rpc: builderv1connect.NewBuilderServiceClient(c.HTTP(), c.URL(), codec.Option())}, nil
}

func (r *Remote) Plan(ctx context.Context, w Work) (*builderv1.Planned, error) {
	res, err := r.rpc.Plan(ctx, connect.NewRequest(w.Proto()))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (r *Remote) Build(ctx context.Context, w Work) (*builderv1.Built, error) {
	res, err := r.rpc.Build(ctx, connect.NewRequest(w.Proto()))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (r *Remote) Cancel(ctx context.Context, which *builderv1.Run) error {
	_, err := r.rpc.Cancel(ctx, connect.NewRequest(which))
	return err
}

func (r *Remote) Seal(ctx context.Context, s *builderv1.Sealing) (*builderv1.Sealed, error) {
	res, err := r.rpc.Seal(ctx, connect.NewRequest(s))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

// Follow is the run's log as the builder streams it. The stream is opened before it
// returns, so a builder that holds no such log is its error here.
func (r *Remote) Follow(ctx context.Context, req *plmv1.FollowRequest) (Events, error) {
	ctx, cancel := context.WithCancel(ctx)
	stream, err := r.rpc.Follow(ctx, connect.NewRequest(req))
	if err != nil {
		cancel()
		return nil, err
	}
	f := &followed{stream: stream, cancel: cancel}
	if !stream.Receive() {
		defer f.Close()
		if err := stream.Err(); err != nil {
			return nil, err
		}
		f.done = true
		return f, nil
	}
	f.first = stream.Msg()
	return f, nil
}

// Close lets go of the builder's connections.
func (r *Remote) Close() error {
	r.conn.Close()
	return nil
}

// followed is a builder's Follow stream, its first event read ahead.
type followed struct {
	stream *connect.ServerStreamForClient[plmv1.Job_Event]
	cancel context.CancelFunc
	first  *plmv1.Job_Event
	done   bool
}

func (f *followed) Receive() (*plmv1.Job_Event, error) {
	if ev := f.first; ev != nil {
		f.first = nil
		return ev, nil
	}
	if f.done || !f.stream.Receive() {
		f.done = true
		if err := f.stream.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	return f.stream.Msg(), nil
}

func (f *followed) Close() error {
	f.cancel()
	return f.stream.Close()
}

// Builders is the builders discovery names beside a plm node, each dialled once and
// kept until Close.
type Builders struct {
	h       service.Host
	mu      sync.Mutex
	dialled map[peer.ID]*Remote
}

// BuildersOn is the builders the finder beside h finds.
func BuildersOn(h service.Host) *Builders {
	return &Builders{h: h, dialled: map[peer.ID]*Remote{}}
}

// Peers is every builder known now, this node's own first when it runs one.
func (r *Builders) Peers() []peer.ID { return r.h.Find(Protocol).Known() }

// At is the builder on id, dialled once.
func (r *Builders) At(id peer.ID) (Builder, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.dialled[id]; ok {
		return c, nil
	}
	c, err := Dial(r.h.Peer().Host(), id)
	if err != nil {
		return nil, err
	}
	r.dialled[id] = c
	return c, nil
}

// Close lets go of every builder dialled.
func (r *Builders) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, c := range r.dialled {
		c.Close()
		delete(r.dialled, id)
	}
	return nil
}
