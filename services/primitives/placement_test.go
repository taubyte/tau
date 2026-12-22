package primitives

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	placements "github.com/taubyte/tau/services/placement/client"
)

// advising is placement answering what it is told, or failing.
type advising struct {
	peers []libp2ppeer.ID
	err   error
}

func (a advising) Advise(context.Context, string, string) ([]placements.Candidate, error) {
	var out []placements.Candidate
	for _, p := range a.peers {
		out = append(out, placements.Candidate{Peer: p})
	}
	return out, a.err
}

// A minute of the clock goes to the node placement advises that is not this one,
// to this one when it is the only one, and to the node discovery names when
// placement cannot be asked.
func TestTheClockGoesWherePlacementAdvises(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	in := servicetest.New(t, mn)
	h := servicetest.As(in, Descriptor.Name)
	other := mn.Mock(ctx)
	t.Cleanup(other.Close)

	to, err := clockNode{h: h, advice: advising{peers: []libp2ppeer.ID{in.ID(), other.ID()}}}.Pick(ctx)
	require.NoError(t, err)
	require.Equal(t, other.ID(), to, "the node handing the clock out kept it")
	to, err = clockNode{h: h, advice: advising{peers: []libp2ppeer.ID{in.ID()}}}.Pick(ctx)
	require.NoError(t, err)
	require.Equal(t, in.ID(), to)
	_, err = clockNode{h: h, advice: advising{err: errors.New("placement is out")}}.Pick(ctx)
	require.Error(t, err, "with placement out and nobody discovered, a node was named")
}

// Primitives tells placement the calls it is answering, counted while each is.
func TestPrimitivesReportsTheCallsItAnswers(t *testing.T) {
	s := &server{}
	var during int64
	c := counting{h: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		during = s.handling.Load()
	}), n: &s.handling}
	c.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/", nil))
	require.Equal(t, int64(1), during)
	require.Equal(t, placements.Report{Room: 1}, reporting{s}.Report())
}
