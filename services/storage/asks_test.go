package storage

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	storagev1 "github.com/taubyte/tau/pkg/proto/gen/tau/storage/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/storage/v1/storagev1connect"
)

// forgetful is a storage node whose first answer to each kind of ask is lost, as a
// network loses one after the ask ran.
type forgetful struct {
	storagev1connect.UnimplementedStorageServiceHandler
	mu    sync.Mutex
	asked map[string]int
}

// answer is Unavailable the first time ask is asked, and nil after.
func (f *forgetful) answer(ask string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.asked[ask]++; f.asked[ask] == 1 {
		return connect.NewError(connect.CodeUnavailable, errors.New("the answer was lost"))
	}
	return nil
}

func (f *forgetful) times(ask string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asked[ask]
}

func (f *forgetful) Hold(context.Context, *connect.Request[storagev1.HoldRequest]) (*connect.Response[storagev1.HoldResponse], error) {
	if err := f.answer("hold"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.HoldResponse{}), nil
}

func (f *forgetful) Append(context.Context, *connect.Request[storagev1.AppendRequest]) (*connect.Response[storagev1.AppendResponse], error) {
	if err := f.answer("append"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.AppendResponse{}), nil
}

func (f *forgetful) Probe(context.Context, *connect.Request[storagev1.ProbeRequest]) (*connect.Response[storagev1.ProbeResponse], error) {
	if err := f.answer("probe"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.ProbeResponse{}), nil
}

func (f *forgetful) Superseded(context.Context, *connect.Request[storagev1.SupersededRequest]) (*connect.Response[storagev1.SupersededResponse], error) {
	if err := f.answer("superseded"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.SupersededResponse{Held: true}), nil
}

func (f *forgetful) Covers(context.Context, *connect.Request[storagev1.CoversRequest]) (*connect.Response[storagev1.CoversResponse], error) {
	if err := f.answer("covers"); err != nil {
		return nil, err
	}
	return connect.NewResponse(&storagev1.CoversResponse{Covered: true}), nil
}

// AN ASK OF ANOTHER STORAGE NODE IS SENT AGAIN WHILE IT IS UNAVAILABLE, as a caller
// sends what the contract says to: a holder whose answer was lost still takes a
// write, and still answers a probe, a collection and a handoff.
func TestAnAskOfAnotherStorageNodeIsSentAgainWhileItIsUnavailable(t *testing.T) {
	at := assetsOf(t, "site-code")
	c := newCluster(t, 1, fixedCatalog{at})
	n := c.nodes[0]
	other := c.mn.Mock(t.Context())
	t.Cleanup(other.Close)
	f := &forgetful{asked: map[string]int{}}
	mux := http.NewServeMux()
	mux.Handle(storagev1connect.NewStorageServiceHandler(f, codec.Option()))
	srv, err := rpc.Listen(t.Context(), other.Host(), Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	servicetest.Meet(t, c.mn, c.peers[0], other, Protocol)

	id := other.ID().String()
	root := testCID(t, "the page")
	n.bytes.(*nodeBytes).put(root, []byte("the page"))
	require.NoError(t, n.askHold(t.Context(), id, root, at, "page", 1))
	require.NoError(t, n.askAppend(t.Context(), id, at, "page", 1, VersionRecord{RootCID: root.String(), Writer: n.self}))
	_, err = n.prove(t.Context(), id, root)
	require.NoError(t, err)
	st, err := n.standingOn(t.Context(), id, Reference{Root: root, Address: at, Name: "page", Stamp: 1})
	require.NoError(t, err)
	require.True(t, st.held)
	require.True(t, n.covers(t.Context(), id, 0, nil))
	for _, ask := range []string{"hold", "append", "probe", "superseded", "covers"} {
		require.GreaterOrEqual(t, f.times(ask), 2, "%s was not sent again", ask)
	}
}
