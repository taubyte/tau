package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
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

func dial(h host.Host, id peer.ID) (*Remote, error) {
	c, err := rpc.NewClient(h, id, Protocol)
	if err != nil {
		return nil, err
	}
	return &Remote{conn: c, rpc: builderv1connect.NewBuilderServiceClient(c.HTTP(), c.URL(), codec.Option())}, nil
}

func (r *Remote) Plan(ctx context.Context, w Work) (*builderv1.Planned, error) {
	res, err := r.rpc.Plan(ctx, connect.NewRequest(w.Proto()))
	if err != nil {
		return nil, turnedAway(err)
	}
	return res.Msg, nil
}

func (r *Remote) Build(ctx context.Context, w Work) (*builderv1.Built, error) {
	res, err := r.rpc.Build(ctx, connect.NewRequest(w.Proto()))
	if err != nil {
		return nil, turnedAway(err)
	}
	return res.Msg, nil
}

// turnedAway is ErrTurnedAway for the one refusal Plan and Build answer with
// FailedPrecondition: a run a cancel reached first.
func turnedAway(err error) error {
	var cerr *connect.Error
	if errors.As(err, &cerr) && cerr.Code() == connect.CodeFailedPrecondition {
		return fmt.Errorf("%w: %s", ErrTurnedAway, cerr.Message())
	}
	return err
}

// Cancel stops the run which, or is ErrNotCancellable: the builder refuses a run in a
// critical zone, and one that has ended.
func (r *Remote) Cancel(ctx context.Context, which *builderv1.Run) error {
	_, err := r.rpc.Cancel(ctx, connect.NewRequest(which))
	var cerr *connect.Error
	if errors.As(err, &cerr) && cerr.Code() == connect.CodeFailedPrecondition {
		return fmt.Errorf("%w: %s", ErrNotCancellable, cerr.Message())
	}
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

// Client is the builders a node's discovery finds, each dialled once and kept until
// Close.
type Client struct {
	node    taupeer.Node
	mu      sync.Mutex
	dialled map[peer.ID]*Remote
}

// New is the builders as a client on n reaches them.
func New(n taupeer.Node) *Client {
	return &Client{node: n, dialled: map[peer.ID]*Remote{}}
}

// Peers is every builder known now, this node's own first when it runs one.
func (r *Client) Peers() []peer.ID { return discovery.Find(r.node, Protocol).Known() }

// At is the builder on id, dialled once.
func (r *Client) At(id peer.ID) (Builder, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.dialled[id]; ok {
		return c, nil
	}
	c, err := dial(r.node.Host(), id)
	if err != nil {
		return nil, err
	}
	r.dialled[id] = c
	return c, nil
}

// Close lets go of every builder dialled.
func (r *Client) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, c := range r.dialled {
		c.Close()
		delete(r.dialled, id)
	}
	return nil
}
