package client

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// Every refusal travels a real stream, since an in-process encode-decode would find
// the sentinel still in the chain.

// grantFor is a grant naming resource id in a project's prod environment.
func grantFor(id string) invoke.Grant {
	return invoke.Grant{Handle: "QmProject/prod/" + id, Label: id}
}

// refusingService answers every QueueSend with whatever refusal the case is
// about, encoded the way a handler encodes one.
type refusingService struct {
	primitivesv1connect.UnimplementedPrimitivesServiceHandler

	mu  sync.Mutex
	err error
}

func (r *refusingService) refuse(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *refusingService) QueueSend(context.Context, *connect.Request[primitivesv1.QueueSendRequest]) (*connect.Response[primitivesv1.Empty], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return nil, Wire(r.err)
}

// refusing is a node that serves nothing but refusals, and a real client onto
// it. No store, no consensus and no declarations: what is under test is the
// table, and a service that had to resolve a resource first could only ever be
// made to produce a handful of the rows.
func refusing(t *testing.T) (*Remote, *refusingService) {
	t.Helper()

	svc := &refusingService{}
	return serving(t, svc), svc
}

// serving is a real client onto a node that serves svc.
func serving(t *testing.T, svc primitivesv1connect.PrimitivesServiceHandler) *Remote {
	t.Helper()
	client, _ := losing(t, svc)
	return client
}

// losing is serving, through a host whose answers are lost when it is told to.
func losing(t *testing.T, svc primitivesv1connect.PrimitivesServiceHandler) (*Remote, *rpctest.Losing) {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })

	server, err := mn.GenPeer()
	require.NoError(t, err)
	caller, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, mn.ConnectAllButSelf())

	mux := http.NewServeMux()
	mux.Handle(primitivesv1connect.NewPrimitivesServiceHandler(svc))

	listener, err := rpc.Listen(t.Context(), server, Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	answers := rpctest.Lose(caller, Protocol)
	client, err := remotes{}.Dial(answers, server.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client, answers
}

// appending lands every append at one cursor.
type appending struct {
	primitivesv1connect.UnimplementedPrimitivesServiceHandler
	ran atomic.Int32
}

func (a *appending) LogAppend(context.Context, *connect.Request[primitivesv1.LogAppendRequest]) (*connect.Response[primitivesv1.LogCursor], error) {
	a.ran.Add(1)
	return connect.NewResponse(&primitivesv1.LogCursor{Cursor: "c1"}), nil
}

// AN APPEND WHOSE ANSWER BROKE ON ITS WAY BACK IS ONE TO ASK AGAIN under its id: the
// log ran it, and the one stream its answer came on reset after the answer's headers.
func TestAnAppendWhoseAnswerBrokeOnItsWayBackIsAskedAgain(t *testing.T) {
	svc := &appending{}
	client, answers := losing(t, svc)

	answers.Next()
	_, err := client.Append(t.Context(), grantFor("QmLog"), "1", []byte("x"))
	require.True(t, rpc.Lost(err), "%v", err)
	require.True(t, Writes{}.Again(err), "a lost answer to a write carrying an id was not asked again")
	require.EqualValues(t, 1, svc.ran.Load())

	cursor, err := client.Append(t.Context(), grantFor("QmLog"), "1", []byte("x"))
	require.NoError(t, err)
	require.Equal(t, "c1", cursor)
}

// refusedFirst refuses its first append as a node not leading the log does, and lands
// every append after it at one cursor.
type refusedFirst struct {
	primitivesv1connect.UnimplementedPrimitivesServiceHandler
	asked, landed atomic.Int32
}

func (r *refusedFirst) LogAppend(context.Context, *connect.Request[primitivesv1.LogAppendRequest]) (*connect.Response[primitivesv1.LogCursor], error) {
	if r.asked.Add(1) == 1 {
		return nil, Wire(ErrNotLeading)
	}
	r.landed.Add(1)
	return connect.NewResponse(&primitivesv1.LogCursor{Cursor: "c1"}), nil
}

// AN APPEND WHOSE REFUSAL BROKE ON ITS WAY BACK IS ASKED AGAIN under its id and lands
// once: a node not leading the log refused it Aborted, and the one stream the refusal
// came on reset while its body was read, which connect alone names Unknown.
func TestAnAppendWhoseRefusalBrokeOnItsWayBackIsAskedAgainAndLandsOnce(t *testing.T) {
	svc := &refusedFirst{}
	client, answers := losing(t, svc)

	answers.Next()
	var errs []error
	var cursor string
	err := rpc.Retry{First: time.Millisecond, Max: time.Millisecond}.Repeat(t.Context(), Writes{}, func(ctx context.Context) error {
		var err error
		cursor, err = client.Append(ctx, grantFor("QmLog"), "1", []byte("x"))
		errs = append(errs, err)
		return err
	})
	require.NoError(t, err, "an append whose refusal was lost was not asked again")
	require.Equal(t, "c1", cursor)
	require.Len(t, errs, 2)
	require.True(t, rpc.Lost(errs[0]), "%v", errs[0])
	require.Equal(t, connect.CodeUnknown, connect.CodeOf(errs[0]), "%v", errs[0])
	require.Equal(t, 1, answers.Lost())
	require.EqualValues(t, 2, svc.asked.Load())
	require.EqualValues(t, 1, svc.landed.Load(), "an append asked again landed twice")
}

// holding lands each append's id once, as the log does, answering an id it holds with
// the cursor it landed at, and keeps the id of every append it was asked.
type holding struct {
	primitivesv1connect.UnimplementedPrimitivesServiceHandler
	mu     sync.Mutex
	asked  []string
	landed map[string]string
}

func (h *holding) LogAppend(_ context.Context, req *connect.Request[primitivesv1.LogAppendRequest]) (*connect.Response[primitivesv1.LogCursor], error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id := req.Msg.GetId()
	h.asked = append(h.asked, id)
	at, held := h.landed[id]
	if !held {
		at = "c" + strconv.Itoa(len(h.landed)+1)
		h.landed[id] = at
	}
	return connect.NewResponse(&primitivesv1.LogCursor{Cursor: at}), nil
}

// AN APPEND WHOSE ANSWER BROKE BEFORE ITS HEADERS IS ASKED AGAIN under its id and lands
// once: the log ran it, and the one stream its answer was to come on reset as the
// answer's headers came, which is Unknown and never Unavailable.
func TestAnAppendWhoseAnswerBrokeBeforeItsHeadersIsAskedAgainAndLandsOnce(t *testing.T) {
	svc := &holding{landed: map[string]string{}}
	client, answers := losing(t, svc)

	answers.NextBeforeHeaders()
	var errs []error
	var cursor string
	err := rpc.Retry{First: time.Millisecond, Max: time.Millisecond}.Repeat(t.Context(), Writes{}, func(ctx context.Context) error {
		var err error
		cursor, err = client.Append(ctx, grantFor("QmLog"), "1", []byte("x"))
		errs = append(errs, err)
		return err
	})
	require.NoError(t, err, "an append whose answer was lost before its headers was not asked again")
	require.Equal(t, "c1", cursor)
	require.Len(t, errs, 2)
	require.True(t, rpc.Lost(errs[0]), "%v", errs[0])
	require.Equal(t, connect.CodeUnknown, connect.CodeOf(errs[0]), "%v", errs[0])
	require.Equal(t, 1, answers.Lost())
	svc.mu.Lock()
	defer svc.mu.Unlock()
	require.Equal(t, []string{"1", "1"}, svc.asked, "the append was not asked again under its id")
	require.Len(t, svc.landed, 1, "an append asked again landed twice")
}

func TestEveryRefusalReachesARemoteCallerAsItReachesALocalOne(t *testing.T) {
	client, svc := refusing(t)
	grant := grantFor("QmSomeQueueTheHandlerNeverLooksAt")

	for _, row := range refusals {
		t.Run(row.err.Error(), func(t *testing.T) {
			svc.refuse(row.err)

			local := TierError(row.err)
			remote := client.Send(t.Context(), grant, "1", []byte("x"))
			require.Error(t, remote, "the handler answered a refusal with success")

			// THE ARM IS THE SAME ONE, which is the half a guest sees.
			assert.Equal(t, armIn(local), armIn(remote),
				"the two arms answer a guest differently")

			// AND THE STATUS SURVIVES, which is the half a caller between the
			// guest and the service decides on.
			assert.Equal(t, row.code, connect.CodeOf(remote))

			// AND THE NAME SURVIVES WHENEVER THE STATUS CARRIES ONE. A status
			// two rows share names neither, and the table is what says which is
			// which — so this assertion reads the table rather than repeating
			// its contents.
			if named, lone := restores[row.code]; lone {
				assert.ErrorIs(t, remote, named)
				assert.Same(t, row.err, named,
					"a status only this row claims came back as another row's name")
			} else {
				assert.NotErrorIs(t, remote, row.err,
					"a name the wire cannot carry was restored anyway")
			}
		})
	}
}

// armIn is the tier arm in a chain, or nil. It is written out rather than read
// off the table so that the assertion above is not checking the table against
// itself.
func armIn(err error) error {
	for _, arm := range []error{
		wasmtier.ErrNotWritable,
		wasmtier.ErrRecordTooLarge,
		wasmtier.ErrBadCursor,
		wasmtier.ErrNotFound,
	} {
		if errors.Is(err, arm) {
			return arm
		}
	}
	return nil
}

func TestAnUnnamedFailureIsUnavailableAndNotInternal(t *testing.T) {
	client, svc := refusing(t)
	svc.refuse(errors.New("the store fell over"))

	err := client.Send(t.Context(), grantFor("QmWhatever"), "1", []byte("x"))
	require.Error(t, err)
	assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	assert.Nil(t, armIn(err), "an unnamed failure was given a guest's variant")
}

// A refusal a leader answered a forwarded call with goes on with its status, which a
// status several rows share could not name: a miss stays a miss at the second hop.
func TestAForwardedRefusalKeepsItsStatus(t *testing.T) {
	hop := remoteError(connect.NewError(connect.CodeNotFound, ErrNoEntry))
	require.Equal(t, connect.CodeNotFound, codeOf(hop))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(Wire(hop)))
	require.Equal(t, connect.CodeUnavailable, codeOf(errors.New("the store fell over")))
}

func TestATaskingKeepsTheNameAndNotTheGuestsArm(t *testing.T) {
	refused := taskError(Wire(NotLeading{Leader: "12D3KooWSomebodyElse"}))

	require.ErrorIs(t, refused, ErrNotLeading)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(refused))
	assert.Nil(t, armIn(refused), "a tasking was handed a variant meant for a guest")
}

// A GRANT WITH NO ADDRESS IN IT is refused at the door, before anything is sent; the
// service's own tests hold the tier to the same.
func TestAGrantThatNamesNothingIsRefusedBeforeItIsSent(t *testing.T) {
	ctx := t.Context()
	client, _ := refusing(t)
	bad := invoke.Grant{Handle: "not-a-handle"}

	require.ErrorIs(t, client.Send(ctx, bad, "1", nil), ErrNoID)
	_, err := client.Claim(ctx, bad, 1)
	require.ErrorIs(t, err, ErrNoID)
	require.ErrorIs(t, client.Settle(ctx, bad, Delivery{}, true), ErrNoID)
	_, err = client.Depth(ctx, bad)
	require.ErrorIs(t, err, ErrNoID)
	_, err = client.Append(ctx, bad, "bad", nil)
	require.ErrorIs(t, err, ErrNoID)
	_, err = client.Read(ctx, bad, "", 1)
	require.ErrorIs(t, err, ErrNoID)
	_, err = RefOf(invoke.Grant{Handle: "p/e/id/"})
	require.ErrorIs(t, err, ErrNoInstance)
	_, err = RefOf(invoke.Grant{Handle: "p//id"})
	require.ErrorIs(t, err, ErrNoEnvironment)

	// AND A NODE THAT SERVES NONE OF IT says so.
	_, err = client.Depth(ctx, grantFor("QmJobs"))
	require.Error(t, err)
	require.Error(t, client.Settle(ctx, grantFor("QmJobs"), Delivery{ID: "1"}, true))
}

func TestNoDeadlineTravelsAsNone(t *testing.T) {
	require.True(t, nanos(0).IsZero())
	require.Zero(t, unixNanos(time.Time{}))
	at := time.Unix(0, 42)
	require.True(t, at.Equal(nanos(unixNanos(at))))
	require.NoError(t, Wire(nil))
	require.Contains(t, NotLeading{}.Error(), "no node leads it yet")
	require.Contains(t, NotLeading{Leader: "QmLeader"}.Error(), "QmLeader does")
}

func TestAgainIsARetryAndNothingElse(t *testing.T) {
	for _, err := range []error{
		ErrUncertain,
		ErrForming,
		NotLeading{Leader: "QmLeader"},
		connect.NewError(connect.CodeUnavailable, errors.New("gone")),
		connect.NewError(connect.CodeAborted, errors.New("moved")),
	} {
		assert.True(t, Writes{}.Again(err), "%v is a retry", err)
	}
	for _, err := range []error{
		nil,
		ErrNoRecordID,
		ErrBadCursor,
		errors.New("a failure nothing named"),
		connect.NewError(connect.CodeInvalidArgument, errors.New("no")),
	} {
		assert.False(t, Writes{}.Again(err), "%v is not a retry", err)
	}
}

func TestACallThatNeverReachedTheServiceIsAskedAgain(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	server, err := mn.GenPeer()
	require.NoError(t, err)
	caller, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, mn.ConnectAllButSelf())

	client, err := remotes{}.Dial(caller, server.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	_, err = client.Append(t.Context(), grantFor("QmLog"), "1", []byte("x"))
	require.True(t, rpc.Unreached(err), "%v", err)
	require.True(t, Writes{}.Again(err))
}
