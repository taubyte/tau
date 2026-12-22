package rpc_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
)

// errNobody is what a view with nothing in it hands back, standing in for the
// ErrNo… sentinel every composition has one of.
var errNobody = errors.New("nothing runs it")

// arm is what a reach dials. It counts its own closing,
// because "the stream was released" is otherwise invisible from outside.
type arm struct {
	name   string
	mu     sync.Mutex
	closed int
}

func (a *arm) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed++
	return nil
}

func (a *arm) closes() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

// dials records every peer a reach dialled, and hands back one arm per peer so
// a caller can tell a kept client from a re-dialled one.
type dials struct {
	mu   sync.Mutex
	made []peer.ID
	arms map[peer.ID]*arm
}

func newDials() *dials { return &dials{arms: map[peer.ID]*arm{}} }

func (d *dials) Dial(id peer.ID) (*arm, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.made = append(d.made, id)
	a := &arm{name: "remote " + id.String()}
	d.arms[id] = a
	return a, nil
}

func (d *dials) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.made)
}

// refused is a dial that must never happen.
type refused struct{ t *testing.T }

func (r refused) Dial(id peer.ID) (*arm, error) {
	r.t.Helper()
	r.t.Fatalf("it dialled %s with nobody to dial", id)
	return nil, nil
}

// broken is a dial that fails with its error.
type broken struct{ err error }

func (b broken) Dial(peer.ID) (*arm, error) { return nil, b.err }

// at is a route that always names one node.
type at peer.ID

func (a at) Pick(context.Context) (peer.ID, error) { return peer.ID(a), nil }

// moving is a route whose answer a test moves.
type moving struct{ answer atomic.Pointer[peer.ID] }

func (m *moving) to(id peer.ID) *moving { m.answer.Store(&id); return m }

func (m *moving) Pick(context.Context) (peer.ID, error) {
	if id := m.answer.Load(); id != nil {
		return *id, nil
	}
	return "", errNobody
}

// nobody is a route with nothing in it.
type nobody struct{}

func (nobody) Pick(context.Context) (peer.ID, error) { return "", errNobody }

// quick is a retry short enough for a test that expects to be refused.
var quick = rpc.Retry{First: time.Millisecond, Max: time.Millisecond, For: 20 * time.Millisecond}

func TestAReachDialsTheNodeTheRouteNames(t *testing.T) {
	other := newHost(t)
	d := newDials()

	r := rpc.Reach(quick, at(other.ID()), d)
	defer r.Close()

	got, err := r.Now(t.Context())
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 1, d.count())

	id, held := r.At()
	assert.True(t, held)
	assert.Equal(t, other.ID(), id)
}

// TestTHESTREAMISKEPTWHILETHEROUTEHOLDS, so a read on the request path is not
// a dial on the request path.
func TestTheStreamIsKeptWhileTheRouteHolds(t *testing.T) {
	other := newHost(t)
	d := newDials()

	r := rpc.Reach(quick, at(other.ID()), d)
	defer r.Close()

	first, err := r.Now(t.Context())
	require.NoError(t, err)
	again, err := r.Now(t.Context())
	require.NoError(t, err)

	assert.Same(t, first, again, "a second call opened a second stream")
	assert.Equal(t, 1, d.count())
}

// TestAMOVEDROUTERELEASESWHATITDIALLED. The answer moving is the one signal
// that a held stream is to nobody in particular.
func TestAMovedRouteReleasesWhatItDialled(t *testing.T) {
	first, second := newHost(t), newHost(t)
	d := newDials()

	route := new(moving).to(first.ID())
	r := rpc.Reach(quick, route, d)
	defer r.Close()

	one, err := r.Now(t.Context())
	require.NoError(t, err)

	route.to(second.ID())
	two, err := r.Now(t.Context())
	require.NoError(t, err)

	assert.NotSame(t, one, two)
	assert.Equal(t, 1, one.closes(), "the stream to the node that is no longer the answer was left open")
	assert.Equal(t, 0, two.closes())
	assert.Equal(t, 2, d.count())

	id, held := r.At()
	assert.True(t, held)
	assert.Equal(t, second.ID(), id)
}

// TestANEMPTYROUTEISAREFUSALWHENLOCALISPREFERRED, and the refusal is the
// caller's own: a composition tests for its sentinel and must still find it.
// An empty route is the route's own refusal, said once the retry runs out.
func TestAnEmptyRouteIsTheRoutesOwnRefusal(t *testing.T) {
	r := rpc.Reach(quick, nobody{}, refused{t})
	defer r.Close()

	_, err := r.Now(t.Context())
	assert.ErrorIs(t, err, errNobody)
}

// TestACALLAFTERCLOSEOPENSANEWSTREAM, so a composition may release its streams
// without ending the reach a still-running node holds.
func TestACallAfterCloseOpensANewStream(t *testing.T) {
	other := newHost(t)
	d := newDials()

	r := rpc.Reach(quick, at(other.ID()), d)
	defer r.Close()

	_, err := r.Now(t.Context())
	require.NoError(t, err)
	require.NoError(t, r.Close())

	_, err = r.Now(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, d.count())
}

// TestACALLERTHATHASALREADYGONEGETSNOSTREAM.
func TestACallerThatHasAlreadyGoneGetsNoStream(t *testing.T) {
	other := newHost(t)

	r := rpc.Reach(quick, at(other.ID()), refused{t})
	defer r.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := r.Now(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}

// TestADIALTHATFAILEDISNOTHELD, so the next call tries again rather than
// handing back whatever the failure left behind.
func TestADialThatFailedIsNotHeld(t *testing.T) {
	other := newHost(t)

	failed := errors.New("the stream would not open")
	r := rpc.Reach(quick, at(other.ID()), broken{failed})
	defer r.Close()

	_, err := r.Now(t.Context())
	require.ErrorIs(t, err, failed)

	_, held := r.At()
	assert.False(t, held)
}
