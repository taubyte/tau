package dns

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/stats"
	"github.com/taubyte/tau/services/manifests"
	placements "github.com/taubyte/tau/services/placement"
	"github.com/taubyte/tau/services/proxy"
)

// Advisor is placement as dns asks it which nodes serve a name (D34).
// *services/placement.Client is one.
type Advisor interface {
	Advise(ctx context.Context, service, resource string) ([]placements.Candidate, error)
}

// withAdvice is placement, which dns answers a name from before the stats view.
func withAdvice(a Advisor) option {
	return func(o *options) error {
		if a == nil {
			return errors.New("dns: a nil advisor")
		}
		o.advice = a
		return nil
	}
}

// served is the nodes accepting connections for name: the proxies holding a socket
// for it, on placement's advice, or as the stats view reports them when placement
// cannot be asked.
func (s *Service) served(ctx context.Context, name string) []stats.Node {
	if s.opts.advice != nil {
		if cs, err := s.opts.advice.Advise(ctx, proxy.Name, name); err == nil {
			return nodesOf(cs, name, true)
		}
	}
	return s.opts.router.Route(name, s.cfg.MaxAge)
}

// gateways is the gateways answering name: those holding its certificate first, on
// placement's advice, or every node the stats view reports running service.
func (s *Service) gateways(ctx context.Context, name, service string) []stats.Node {
	if s.opts.advice != nil {
		if cs, err := s.opts.advice.Advise(ctx, service, name); err == nil && len(cs) > 0 {
			return nodesOf(cs, name, false)
		}
	}
	return s.opts.router.Route(service, s.cfg.MaxAge)
}

// nodesOf is candidates as the rows dns answers from, one per node, its sockets for
// name among them; holding keeps only the nodes holding name.
func nodesOf(cs []placements.Candidate, name string, holding bool) []stats.Node {
	var out []stats.Node
	at := map[string]int{}
	for _, c := range cs {
		if holding && !c.Holds {
			continue
		}
		id := c.Peer.String()
		i, seen := at[id]
		if !seen {
			i = len(out)
			at[id] = i
			out = append(out, stats.Node{Peer: id, Addresses: c.Addresses, Ready: true, Load: 1 - c.Room})
		}
		if c.Holds && c.Port != 0 {
			out[i].Sockets = append(out[i].Sockets, stats.Socket{Host: name, Protocol: c.Protocol, Transport: c.Transport, Port: uint16(c.Port)})
		}
	}
	return out
}

// reportEvery is how often dns reports itself to placement, and zonesWithin how long
// one report may spend reading the zones of the projects its worker holds.
const (
	reportEvery = 10 * time.Second
	zonesWithin = 2 * time.Second
)

// reporting is what dns tells placement: the zones it holds, the queries it is
// answering, and where clients reach it. It refuses nothing for want of room. The
// zones are the cloud's own, which every dns node serves, and those the projects
// its worker holds declare (D42).
type reporting struct {
	s      *Service
	h      service.Host
	cloud  []string
	beside workerBeside
}

func (r reporting) Report() placements.Report {
	out := placements.Report{Room: 1, Handling: uint64(max(0, r.s.handling.Load())), Addresses: peer.ClientAddresses(r.h.Peer().Host())}
	for _, z := range r.zones() {
		out.Placements = append(out.Placements, placements.Placement{Resource: z})
	}
	return out
}

func (r reporting) zones() []string {
	held := map[string]bool{}
	for _, z := range r.cloud {
		if z != "" {
			held[z] = true
		}
	}
	if r.beside != nil {
		ctx, cancel := context.WithTimeout(context.Background(), zonesWithin)
		defer cancel()
		for _, d := range r.beside.Placements() {
			project, environment, ok := strings.Cut(d, "/")
			if !ok {
				continue
			}
			proj, _, err := r.beside.At(ctx, manifests.Deployment{Project: project, Environment: environment})
			if err != nil {
				continue
			}
			for _, z := range proj.Zones() {
				held[z.Fqdn] = true
			}
		}
	}
	out := make([]string, 0, len(held))
	for z := range held {
		out = append(out, z)
	}
	sort.Strings(out)
	return out
}

// reportTo runs dns's report to placement until dns closes.
func (s *Service) reportTo(h service.Host, advice *placements.Client, cloud []string, beside workerBeside) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		advice.Reporting(ctx, Name, reportEvery, reporting{s: s, h: h, cloud: cloud, beside: beside})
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
