package client

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// answering is a keyring node that answers every call with err.
type answering struct {
	keyringv1connect.UnimplementedKeyringServiceHandler
	err error
}

func (a answering) Rings(context.Context, *connect.Request[keyringv1.Empty]) (*connect.Response[keyringv1.RingList], error) {
	return nil, a.err
}

func (a answering) Key(context.Context, *connect.Request[keyringv1.KeyRequest]) (*connect.Response[keyringv1.StoredKey], error) {
	return nil, a.err
}

func (a answering) Partial(context.Context, *connect.Request[keyringv1.KeyRequest]) (*connect.Response[keyringv1.PartialDecryption], error) {
	return nil, a.err
}

var (
	reset   = connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
	refusal = connect.NewError(connect.CodeFailedPrecondition, errors.New("refused"))
	missing = connect.NewError(connect.CodeNotFound, errors.New("not found"))
)

// A ring no node could be asked for is one to ask for again, as the failure was.
func TestARingNoNodeCouldBeAskedForIsAskedForAgain(t *testing.T) {
	c := reaching(t, answering{err: reset})
	_, err := c.ring(t.Context(), "r")
	require.ErrorIs(t, err, ErrUnreachable)
	require.True(t, rpctest.SendAgain(err), "%v", err)
}

// Whichever node failed first, a call one node failed as the network fails one is
// sent again: asked again, that node may answer.
func TestACallANodeMayAnswerWhenAskedAgainIsSentAgain(t *testing.T) {
	c := reaching(t, answering{err: refusal}, answering{err: reset})
	_, err := c.key(t.Context(), someRef, 1, "")
	require.ErrorIs(t, err, ErrUnreachable)
	require.True(t, rpctest.SendAgain(err), "%v", err)

	open := reaching(t, answering{err: missing}, answering{err: reset})
	public, err := tdh.Group.Generator().MarshalBinary()
	require.NoError(t, err)
	open.rings["r"] = &keyringv1.Ring{Id: "r", Public: public, Threshold: 1, Peers: []string{open.ids[0].String(), open.ids[1].String()}}
	_, err = open.open(t.Context(), &keyringv1.StoredKey{Ref: someRef, Version: 1, Ring: "r"})
	require.ErrorContains(t, err, "partial decryptions")
	require.True(t, rpctest.SendAgain(err), "%v", err)
}

// A ring offered and refused whose next could not be read from every node is no
// ring yet, to be asked for again.
func TestARingLookedForPastARefusalOnANodeThatFailedIsAskedForAgain(t *testing.T) {
	older, _ := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true}}
	c := reaching(t, offering{rings: []*keyringv1.Ring{older}, leader: l}, answering{err: reset})
	_, _, err := c.store(t.Context(), someRef, dek)
	require.ErrorIs(t, err, ErrNoRing)
	require.True(t, rpctest.SendAgain(err), "%v", err)
}
