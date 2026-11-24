package primitives

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	primitivesv1 "github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/primitives/v1/primitivesv1connect"
)

// Every refusal travels a real stream, since an in-process encode-decode would find
// the sentinel still in the chain.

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
	return nil, wire(r.err)
}

// refusing is a node that serves nothing but refusals, and a real client onto
// it. No store, no consensus and no declarations: what is under test is the
// table, and a service that had to resolve a resource first could only ever be
// made to produce a handful of the rows.
func refusing(t *testing.T) (*Client, *refusingService) {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })

	server, err := mn.GenPeer()
	require.NoError(t, err)
	caller, err := mn.GenPeer()
	require.NoError(t, err)
	require.NoError(t, mn.LinkAll())
	require.NoError(t, mn.ConnectAllButSelf())

	svc := &refusingService{}
	mux := http.NewServeMux()
	mux.Handle(primitivesv1connect.NewPrimitivesServiceHandler(svc))

	listener, err := rpc.Listen(t.Context(), server, Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })

	client, err := NewClient(caller, server.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })

	return client, svc
}

func TestEveryRefusalReachesARemoteCallerAsItReachesALocalOne(t *testing.T) {
	client, svc := refusing(t)
	grant := grantFor("QmSomeQueueTheHandlerNeverLooksAt")

	for _, row := range refusals {
		t.Run(row.err.Error(), func(t *testing.T) {
			svc.refuse(row.err)

			local := tierError(row.err)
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
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(wire(hop)))
	require.Equal(t, connect.CodeUnavailable, codeOf(errors.New("the store fell over")))
}

func TestATaskingKeepsTheNameAndNotTheGuestsArm(t *testing.T) {
	refused := taskError(wire(NotLeading{Leader: "12D3KooWSomebodyElse"}))

	require.ErrorIs(t, refused, ErrNotLeading)
	assert.Equal(t, connect.CodeAborted, connect.CodeOf(refused))
	assert.Nil(t, armIn(refused), "a tasking was handed a variant meant for a guest")
}

// A GRANT WITH NO ADDRESS IN IT is refused at the door, by the tier and the client
// alike, before anything is asked of a store or a stream.
func TestAGrantThatNamesNothingIsRefusedOnEitherArm(t *testing.T) {
	ctx := t.Context()
	client, _ := refusing(t)
	h := starting(t)
	bad := invoke.Grant{Handle: "not-a-handle"}

	for name, arm := range map[string]interface {
		Send(context.Context, invoke.Grant, string, []byte) error
		Claim(context.Context, invoke.Grant, int) ([]Delivery, error)
		Settle(context.Context, invoke.Grant, Delivery, bool) error
		Depth(context.Context, invoke.Grant) (Depth, error)
		Append(context.Context, invoke.Grant, []byte) (string, error)
		Read(context.Context, invoke.Grant, string, uint32) ([]wasmtier.Record, error)
	}{"tier": h.Local(), "client": client} {
		require.Error(t, arm.Send(ctx, bad, "1", nil), name)
		_, err := arm.Claim(ctx, bad, 1)
		require.Error(t, err, name)
		require.Error(t, arm.Settle(ctx, bad, Delivery{}, true), name)
		_, err = arm.Depth(ctx, bad)
		require.Error(t, err, name)
		_, err = arm.Append(ctx, bad, nil)
		require.Error(t, err, name)
		_, err = arm.Read(ctx, bad, "", 1)
		require.Error(t, err, name)
	}

	// AND A NODE THAT SERVES NONE OF IT says so through the client.
	_, err := client.Depth(ctx, grantFor(jobsID))
	require.Error(t, err)
	require.Error(t, client.Settle(ctx, grantFor(jobsID), Delivery{ID: "1"}, true))
}

func TestNoDeadlineTravelsAsNone(t *testing.T) {
	require.True(t, nanos(0).IsZero())
	require.Zero(t, unixNanos(time.Time{}))
	at := time.Unix(0, 42)
	require.True(t, at.Equal(nanos(unixNanos(at))))
	require.NoError(t, wire(nil))
	require.Contains(t, NotLeading{}.Error(), "no node leads it yet")
	require.Contains(t, NotLeading{Leader: "QmLeader"}.Error(), "QmLeader does")
}

func TestAClosedServiceWaitsForNoLeader(t *testing.T) {
	h := starting(t)
	require.NoError(t, h.WaitForLeader(t.Context()))
	require.NoError(t, h.Close())
	require.ErrorIs(t, h.WaitForLeader(t.Context()), ErrClosed)

	waiting := starting(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	waiting.formMu.Lock()
	formed := waiting.forming
	waiting.forming = make(chan struct{})
	waiting.formMu.Unlock()
	require.ErrorIs(t, waiting.WaitForLeader(ctx), context.Canceled, "a group still forming is waited for only as long as the caller waits")
	waiting.formMu.Lock()
	waiting.forming = formed
	waiting.formMu.Unlock()
}
