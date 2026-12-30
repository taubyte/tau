package client

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// leader keeps a key to any ring it has not retired, and records each ring asked.
type leader struct {
	retired map[string]bool

	mu    sync.Mutex
	asked []string
}

func (l *leader) ask(ring string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, ring)
	return !l.retired[ring]
}

func (l *leader) rings() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.asked)
}

// offering is one keyring node: it offers the rings it has applied and sends a
// store on to the leader.
type offering struct {
	keyringv1connect.UnimplementedKeyringServiceHandler
	rings  []*keyringv1.Ring
	leader *leader
}

func (o offering) Rings(context.Context, *connect.Request[keyringv1.Empty]) (*connect.Response[keyringv1.RingList], error) {
	return connect.NewResponse(&keyringv1.RingList{Rings: o.rings}), nil
}

func (o offering) Store(_ context.Context, req *connect.Request[keyringv1.StoreRequest]) (*connect.Response[keyringv1.Stored], error) {
	ring := req.Msg.GetRing()
	if !o.leader.ask(ring) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("ring "+ring+": keyring: not found"))
	}
	return connect.NewResponse(&keyringv1.Stored{Stored: true, Newest: &keyringv1.StoredKey{Ring: ring, Version: 1}}), nil
}

// reached is a client of keyring nodes, on the first of them.
type reached struct {
	*Client
	mn  *taupeer.Mocknet
	ids []peer.ID
}

// faults is how many faults the network has made between the client's node and the
// others.
func (r reached) faults() uint64 {
	var n uint64
	for _, id := range r.ids[1:] {
		n += r.mn.Faulted(r.ids[0], id)
	}
	return n
}

// reaching is a client of the keyring nodes answering as handlers do, each on a node
// of its own. The client is on the first, which its discovery finds first.
func reaching(t *testing.T, handlers ...keyringv1connect.KeyringServiceHandler) reached {
	t.Helper()
	mn := peertest.Net(t)
	var (
		nodes []*servicetest.Instance
		ids   []peer.ID
	)
	for _, h := range handlers {
		n := servicetest.New(t, mn, nodes...)
		mux := http.NewServeMux()
		mux.Handle(keyringv1connect.NewKeyringServiceHandler(h, codec.Option()))
		srv, err := rpc.Listen(t.Context(), n.Host(), Protocol, mux)
		require.NoError(t, err)
		t.Cleanup(func() { srv.Close() })
		nodes = append(nodes, n)
		ids = append(ids, n.ID())
	}
	servicetest.Finds(t, nodes[0], Protocol, ids...)
	c := New(nodes[0])
	t.Cleanup(func() { c.Close() })
	return reached{Client: c, mn: mn, ids: ids}
}

// twoRings is an older ring over three live peers, which best prefers, and a newer
// one over two.
func twoRings(t *testing.T) (older, newer *keyringv1.Ring) {
	t.Helper()
	public, err := tdh.Group.Generator().MarshalBinary()
	require.NoError(t, err)
	older = &keyringv1.Ring{Id: "older", Public: public, Threshold: 2, Live: 3, Peers: []string{"a", "b", "c"}}
	newer = &keyringv1.Ring{Id: "newer", Public: public, Threshold: 2, Live: 2, Peers: []string{"a", "b", "c"}}
	require.Equal(t, older, best([]*keyringv1.Ring{newer, older}), "the ring best prefers is the one retired")
	return older, newer
}

var (
	someRef = &keyringv1.KeyRef{Owner: "vault", Name: []string{"p", "shop"}}
	dek     = bytes.Repeat([]byte{7}, 32)
)

func TestAKeyGoesToAnotherRingWhenTheOneOfferedWasRetired(t *testing.T) {
	older, newer := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true}}
	c := reaching(t, offering{rings: []*keyringv1.Ring{newer, older}, leader: l})

	sk, key, err := c.store(t.Context(), someRef, dek)
	require.NoError(t, err)
	require.Equal(t, "newer", sk.GetRing())
	require.Equal(t, dek, key)
	require.Equal(t, []string{"older", "newer"}, l.rings())
}

// A node that has not applied the newer ring offers only the retired one, so the
// next is looked for at every node.
//
// Which rings the leader was asked is one store's only when the network carried
// it intact: a store sent again asks again, so the step runs on fresh nodes until
// one is.
func TestARingRetiredOnTheLeaderIsLookedPastAtEveryNode(t *testing.T) {
	older, newer := twoRings(t)
	for {
		l := &leader{retired: map[string]bool{"older": true}}
		c := reaching(t,
			offering{rings: []*keyringv1.Ring{older}, leader: l},
			offering{rings: []*keyringv1.Ring{newer, older}, leader: l},
		)

		before := c.faults()
		sk, err := rpctest.Again(t, func() (*keyringv1.StoredKey, error) {
			sk, _, err := c.store(t.Context(), someRef, dek)
			return sk, err
		})
		require.NoError(t, err)
		require.Equal(t, "newer", sk.GetRing())
		asked := l.rings()
		if c.faults() == before {
			require.Equal(t, []string{"older", "newer"}, asked, "the first node's offer was not the one asked first")
			return
		}
		require.Equal(t, "older", asked[0], "the first node's offer was not the one asked first")
		require.Equal(t, []string{"newer"}, slices.DeleteFunc(asked, func(r string) bool { return r == "older" }), "the newer ring was asked for more than the one store it took")
	}
}

func TestAKeyEveryRingRefusesIsNotStored(t *testing.T) {
	older, newer := twoRings(t)
	l := &leader{retired: map[string]bool{"older": true, "newer": true}}
	c := reaching(t, offering{rings: []*keyringv1.Ring{newer, older}, leader: l})

	_, _, err := c.store(t.Context(), someRef, dek)
	require.ErrorIs(t, err, ErrNoRing)
	require.Equal(t, []string{"older", "newer"}, l.rings(), "each ring is asked once")
}
