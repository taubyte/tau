package gateway

import (
	"context"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	placements "github.com/taubyte/tau/services/placement/client"
)

// reportEvery is how often a gateway reports itself to placement.
const reportEvery = 10 * time.Second

// Held is the names a gateway holds a certificate for. *services/cm/client.Client is one.
type Held interface {
	Held() []string
}

// reporting is what a gateway tells placement: the domains it holds a certificate
// for, which dns answers a name with first, the requests it is handling, and where
// clients reach it. A gateway refuses nothing for want of room, so its room is
// whole, and what it is handling orders gateways.
type reporting struct {
	s     *Service
	h     service.Host
	certs Held
}

func (r reporting) Report() placements.Report {
	out := placements.Report{Room: 1, Handling: r.s.Handling(), Addresses: peer.ClientAddresses(r.h.Peer().Host())}
	if r.certs != nil {
		for _, name := range r.certs.Held() {
			out.Placements = append(out.Placements, placements.Placement{Resource: name})
		}
	}
	return out
}

// Handling is how many requests this gateway is answering now.
func (s *Service) Handling() uint64 { return uint64(max(0, s.handling.Load())) }

// reportTo runs the gateway's report to placement until the gateway closes.
func (s *Service) reportTo(h service.Host, certs Held) {
	client := placements.New(h.Peer())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Reporting(ctx, gatewayclient.Descriptor.Name, reportEvery, reporting{s: s, h: h, certs: certs})
	}()
	s.owned = append(s.owned, stopping{cancel: cancel, done: done}, client)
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
