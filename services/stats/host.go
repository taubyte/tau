package stats

import (
	"context"
	"slices"

	"github.com/taubyte/tau/p2p/peer"

	"github.com/taubyte/tau/core/service"
)

// Reports is a running service's part of what its node says about itself: a name it
// answers to beyond its own, the sockets it accepts, what it knows about placement.
type Reports interface {
	Report(*Snapshot)
}

// Start runs stats on an instance: its reports gossiped on the peer, scoped to
// the instance's cloud, saying what the instance runs.
func (s *server) Descriptor() service.Descriptor { return Descriptor }

func (s *server) Start(ctx context.Context, h service.Host) error {
	var cfg Config
	if err := h.Config(&cfg); err != nil {
		return err
	}
	bus, err := NewBus(h.Peer().Messaging(), h.Cloud())
	if err != nil {
		return err
	}
	if err := s.assemble(h.Peer().Host(), cfg, withBus(bus), withReporter(instanceReport{h})); err != nil {
		return err
	}
	if err := s.serve(ctx); err != nil {
		return err
	}
	h.Serve(Protocol, s)
	return nil
}

// instanceReport is what an instance says about itself: the services it runs, and
// whatever each of them adds. Load is zero and said to be: nothing measures it, and
// zero in a fleet that all reports zero is true.
type instanceReport struct{ h service.Host }

func (r instanceReport) Snapshot(context.Context) (Snapshot, error) {
	snap := Snapshot{Ready: true, Addresses: peer.ClientAddresses(r.h.Peer().Host())}
	for _, running := range r.h.Running() {
		if running.Name != "" {
			snap.Serving = append(snap.Serving, running.Name)
		}
		if part, ok := running.Service.(Reports); ok {
			part.Report(&snap)
		}
		// THE SERVICES THE NODE WAS CONFIGURED WITH, from the first report: a node
		// is routed to for them as soon as it says anything.
		if configured, ok := running.Service.(service.Configured); ok {
			snap.Serving = append(snap.Serving, configured.Services()...)
		}
	}
	slices.Sort(snap.Serving)
	snap.Serving = slices.Compact(snap.Serving)
	return snap, nil
}
