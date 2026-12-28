package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"connectrpc.com/connect"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/proto/codec"
	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1/builderv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
)

// aBuilder answers the builder's protocol with what it was told: events for a
// follow, then the end it was given.
type aBuilder struct {
	events []*plmv1.Job_Event
	end    error
	asked  []string
}

func (b *aBuilder) Plan(_ context.Context, req *connect.Request[builderv1.Work]) (*connect.Response[builderv1.Planned], error) {
	b.asked = append(b.asked, "plan "+req.Msg.GetJobId())
	if req.Msg.GetJobId() == "cancelled" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("job cancelled was cancelled before its run arrived"))
	}
	return connect.NewResponse(&builderv1.Planned{Environments: []string{"prod"}, Said: req.Msg.GetPrelude()}), nil
}

func (b *aBuilder) Build(_ context.Context, req *connect.Request[builderv1.Work]) (*connect.Response[builderv1.Built], error) {
	b.asked = append(b.asked, "build "+req.Msg.GetEnvironment())
	switch req.Msg.GetJobId() {
	case "cancelled":
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("job cancelled was cancelled before its run arrived"))
	case "busy":
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("already running a job"))
	}
	return connect.NewResponse(&builderv1.Built{Stored: []*builderv1.Stored{{ResourceId: "QmR", Cid: "bafy"}}}), nil
}

func (b *aBuilder) Cancel(_ context.Context, req *connect.Request[builderv1.Run]) (*connect.Response[plmv1.Empty], error) {
	b.asked = append(b.asked, "cancel "+req.Msg.GetJobId())
	if req.Msg.GetJobId() == "publishing" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("job publishing is publishing"))
	}
	return connect.NewResponse(&plmv1.Empty{}), nil
}

func (b *aBuilder) Seal(_ context.Context, req *connect.Request[builderv1.Sealing]) (*connect.Response[builderv1.Sealed], error) {
	b.asked = append(b.asked, "seal "+req.Msg.GetStatus().String())
	return connect.NewResponse(&builderv1.Sealed{Log: "bafylog"}), nil
}

func (b *aBuilder) Follow(_ context.Context, _ *connect.Request[plmv1.FollowRequest], stream *connect.ServerStream[plmv1.Job_Event]) error {
	for _, ev := range b.events {
		if err := stream.Send(ev); err != nil {
			return err
		}
	}
	return b.end
}

func servedBuilder(t *testing.T, b *aBuilder) (*Remote, libp2ppeer.ID) {
	t.Helper()
	mn := newMocknet(t)
	at := newHost(t, mn)
	mux := http.NewServeMux()
	mux.Handle(builderv1connect.NewBuilderServiceHandler(b, codec.Option()))
	serve(t, at, Protocol, mux)
	c, err := dial(newHost(t, mn), at.ID())
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c, at.ID()
}

func TestABuilderIsReachedOverItsProtocol(t *testing.T) {
	b := &aBuilder{events: []*plmv1.Job_Event{{Kind: &plmv1.Job_Event_Message{Message: "cloning"}}}}
	c, _ := servedBuilder(t, b)
	ctx := t.Context()

	planned, err := c.Plan(ctx, Work{JobID: "j", Prelude: "said"})
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, planned.GetEnvironments())
	require.Equal(t, "said", planned.GetSaid(), "the work crosses whole")
	built, err := c.Build(ctx, Work{JobID: "j", Environment: "prod"})
	require.NoError(t, err)
	require.Equal(t, "bafy", built.GetStored()[0].GetCid())
	require.NoError(t, c.Cancel(ctx, &builderv1.Run{JobId: "j", Attempt: 1}))
	sealed, err := c.Seal(ctx, &builderv1.Sealing{Run: &builderv1.Run{JobId: "j", Attempt: 1}, Status: plmv1.JobStatus_JobStatusSuccess})
	require.NoError(t, err)
	require.Equal(t, "bafylog", sealed.GetLog())
	require.Equal(t, []string{"plan j", "build prod", "cancel j", "seal JobStatusSuccess"}, b.asked)
	err = c.Cancel(ctx, &builderv1.Run{JobId: "publishing", Attempt: 1})
	require.ErrorIs(t, err, ErrNotCancellable, "a refusal is the client's to name")
	require.ErrorContains(t, err, "job publishing is publishing")

	events, err := c.Follow(ctx, &plmv1.FollowRequest{JobId: "j", Attempt: 1})
	require.NoError(t, err)
	ev, err := events.Receive()
	require.NoError(t, err)
	require.Equal(t, "cloning", ev.GetMessage(), "the first event read ahead is the first handed over")
	_, err = events.Receive()
	require.ErrorIs(t, err, io.EOF)
	_, err = events.Receive()
	require.ErrorIs(t, err, io.EOF, "an ended follow stays ended")
	require.NoError(t, events.Close())
}

func TestARunACancelReachedFirstIsNamedTurnedAway(t *testing.T) {
	c, _ := servedBuilder(t, &aBuilder{})
	ctx := t.Context()

	_, err := c.Build(ctx, Work{JobID: "cancelled", Environment: "prod"})
	require.ErrorIs(t, err, ErrTurnedAway)
	require.ErrorContains(t, err, "job cancelled was cancelled before its run arrived")
	_, err = c.Plan(ctx, Work{JobID: "cancelled"})
	require.ErrorIs(t, err, ErrTurnedAway)

	_, err = c.Build(ctx, Work{JobID: "busy", Environment: "prod"})
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrTurnedAway, "only a cancel's refusal is a run turned away")
}

func TestAFollowSaysHowItEnded(t *testing.T) {
	refused := connect.NewError(connect.CodeNotFound, errors.New("no such log"))
	c, _ := servedBuilder(t, &aBuilder{end: refused})
	_, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "j", Attempt: 1})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a refusal before any event is the follow's own error")

	c, _ = servedBuilder(t, &aBuilder{})
	empty, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "j", Attempt: 1})
	require.NoError(t, err)
	_, err = empty.Receive()
	require.ErrorIs(t, err, io.EOF, "a log with nothing past the offset ends at once")
	empty.Close()

	broke := connect.NewError(connect.CodeUnavailable, errors.New("the log went"))
	c, _ = servedBuilder(t, &aBuilder{events: []*plmv1.Job_Event{{}}, end: broke})
	cut, err := c.Follow(t.Context(), &plmv1.FollowRequest{JobId: "j", Attempt: 1})
	require.NoError(t, err)
	_, err = cut.Receive()
	require.NoError(t, err)
	_, err = cut.Receive()
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a follow cut short says so")
	cut.Close()
}

func TestABuilderThatDoesNotAnswerIsAnError(t *testing.T) {
	mn := newMocknet(t)
	c, err := dial(newHost(t, mn), newHost(t, mn).ID())
	require.NoError(t, err, "a client is made before anything is dialled")
	t.Cleanup(func() { c.Close() })
	ctx := t.Context()
	_, err = c.Plan(ctx, Work{})
	require.Error(t, err)
	_, err = c.Build(ctx, Work{})
	require.Error(t, err)
	require.Error(t, c.Cancel(ctx, &builderv1.Run{}))
	_, err = c.Seal(ctx, &builderv1.Sealing{})
	require.Error(t, err)
	_, err = c.Follow(ctx, &plmv1.FollowRequest{})
	require.Error(t, err)

	_, err = dial(newHost(t, mn), "")
	require.Error(t, err, "nobody is no builder")
}

// The builders are whom discovery finds, this node's own first when it runs one,
// reached over the route the node keeps to itself.
func TestTheBuildersAreWhomDiscoveryFindsThisNodeFirst(t *testing.T) {
	mn := peertest.Net(t)
	p := newNode(t, mn)
	builders := New(p)
	t.Cleanup(func() { builders.Close() })
	require.Empty(t, builders.Peers(), "nothing found and none here is no builder")

	elsewhere := newNode(t, mn)
	serveBuilder(t, elsewhere, &aBuilder{})
	servicetest.Meet(t, mn, p, elsewhere, Protocol)
	far := elsewhere.ID()
	serveBuilder(t, p, &aBuilder{})
	servicetest.Finds(t, p, Protocol, p.ID())
	require.Equal(t, []libp2ppeer.ID{p.ID(), far}, builders.Peers())

	here, err := builders.At(p.ID())
	require.NoError(t, err)
	planned, err := here.Plan(t.Context(), Work{JobID: "j"})
	require.NoError(t, err, "the builder on this node was not reached")
	require.Equal(t, []string{"prod"}, planned.GetEnvironments())

	first, err := builders.At(far)
	require.NoError(t, err)
	again, err := builders.At(far)
	require.NoError(t, err)
	require.Same(t, first, again, "a builder is dialled once")
	require.NoError(t, builders.Close())

	none := newNode(t, mn)
	alone := New(none)
	t.Cleanup(func() { alone.Close() })
	_, err = alone.At(none.ID())
	require.NoError(t, err, "with none beside it, this node's id is dialled like any other")
	_, err = builders.At("")
	require.Error(t, err)
}
