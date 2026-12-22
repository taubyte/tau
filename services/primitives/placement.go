package primitives

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	placements "github.com/taubyte/tau/services/placement/client"
)

// reportEvery is how often primitives reports itself to placement, and clockWindow
// what it asks placement about to hand a minute of the clock out: every primitives
// node may take one, so the answer is the nodes by what they are handling.
const (
	reportEvery = 10 * time.Second
	clockWindow = "cron"
)

// reporting is what primitives tells placement: the calls it is answering. Its
// queues and logs live in one group every primitives node holds, so it places none
// of its own, and it refuses nothing for want of room.
type reporting struct{ s *server }

func (r reporting) Report() placements.Report {
	return placements.Report{Room: 1, Handling: uint64(max(0, r.s.handling.Load()))}
}

// counting counts the calls a handler is answering.
type counting struct {
	h http.Handler
	n *atomic.Int64
}

func (c counting) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.n.Add(1)
	defer c.n.Add(-1)
	c.h.ServeHTTP(w, r)
}

// Advisor is placement as primitives asks it who takes the clock.
// *services/placement/client.Client is one.
type Advisor interface {
	Advise(ctx context.Context, service, resource string) ([]placements.Candidate, error)
}

// clockNode picks the node a minute of the clock goes to: the one placement advises
// that is not this one, since a node handing work out should not keep it while
// others can take it; when placement cannot be asked, another node discovery names,
// and this one when it names none but this one serves.
type clockNode struct {
	h      service.Host
	advice Advisor
}

func (n clockNode) Pick(ctx context.Context) (libp2ppeer.ID, error) {
	h := n.h
	self := h.Peer().ID()
	if cs, err := n.advice.Advise(ctx, Descriptor.Name, clockWindow); err == nil && len(cs) > 0 {
		for _, c := range cs {
			if c.Peer != self {
				return c.Peer, nil
			}
		}
		return self, nil
	}
	if others := service.Serving(h.Peer(), Protocol); len(others) > 0 {
		return others[0], nil
	}
	found, err := service.Found(h.Peer(), Protocol)
	if err != nil {
		return "", err
	}
	return found[0], nil
}

// reportTo runs primitives' report to placement until primitives closes.
func (s *server) reportTo(client *placements.Client) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Reporting(ctx, Descriptor.Name, reportEvery, reporting{s})
	}()
	s.owned = append(s.owned, stopping{cancel: cancel, done: done})
}

// stopping is a loop Close stops, waiting for it to end.
type stopping struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (s stopping) Close() error {
	s.cancel()
	<-s.done
	return nil
}
