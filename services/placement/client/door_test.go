package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/placement/placementtest"
)

// held is routes that answer once let go, so a request can be caught in flight.
type held struct {
	in, out chan struct{}
}

func (h held) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.in <- struct{}{}
	<-h.out
	w.WriteHeader(http.StatusNoContent)
}

// A public service's door counts the requests it is answering and tells placement,
// as a service whose room is whole, until it is closed.
func TestADoorReportsTheRequestsItIsAnswering(t *testing.T) {
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	p := placementtest.Serve(t, at)
	routes := held{in: make(chan struct{}), out: make(chan struct{})}
	// The door's node waits for placement as a node does: a dropped connection makes
	// its discovery doubt placement for longer than the moment a test node is given.
	in := servicetest.New(t, mn, at)
	rpc.SetRetry(in, rpc.Retry{})
	door := placements.New(in).Door("control", routes)

	require.Eventually(t, func() bool { return len(p.Updates("control")) > 0 }, 10*time.Second, 10*time.Millisecond, "the door never reported")
	first := p.Updates("control")[0]
	require.Equal(t, 1.0, first.GetRoom())
	require.Zero(t, first.GetHandling())

	answered := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		door.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		answered <- rec.Code
	}()
	<-routes.in
	require.Equal(t, uint64(1), door.Report().Handling, "a request in flight")
	require.Equal(t, 1.0, door.Report().Room)
	close(routes.out)
	require.Equal(t, http.StatusNoContent, <-answered, "answered by the routes it wraps")
	require.Zero(t, door.Report().Handling)

	require.NoError(t, door.Close(), "closed once its reports have ended")

	var never *placements.Door
	require.NoError(t, never.Close(), "a door never made closes nothing")
}
