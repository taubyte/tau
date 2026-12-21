package dns

import (
	"context"
	"sort"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/services/dns/zone"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
)

// served is the nodes a client is sent to for name: of the proxies holding a socket
// for it, those placement says to use now (D9, D34); none when placement cannot be
// asked. Any proxy holding it serves a connection that reaches it.
func (s *Service) served(ctx context.Context, name string) []node {
	cs, err := s.from.advice.Carried(ctx, proxyclient.Name, name)
	if err != nil {
		return nil
	}
	return nodesOf(cs, name, true)
}

// gateways is the gateways answering name, those holding its certificate first, on
// placement's advice (D34); none when placement cannot be asked.
func (s *Service) gateways(ctx context.Context, name, service string) []node {
	cs, err := s.from.advice.Advise(ctx, service, name)
	if err != nil {
		return nil
	}
	return nodesOf(cs, name, false)
}

// nodesOf is candidates as the rows dns answers from, one per node, its sockets for
// name among them; holding keeps only the nodes holding name.
func nodesOf(cs []placements.Candidate, name string, holding bool) []node {
	var out []node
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
			out = append(out, node{Peer: id, Addresses: c.Addresses, Load: 1 - c.Room})
		}
		if c.Holds && c.Port != 0 {
			out[i].Sockets = append(out[i].Sockets, socket{Host: name, Protocol: c.Protocol, Transport: c.Transport, Port: uint16(c.Port)})
		}
	}
	return out
}

// reportEvery is how often dns reports itself to placement, and zonesWithin how long
// one report may spend reading the zones of the deployments placed in its region.
const (
	reportEvery = 10 * time.Second
	zonesWithin = 2 * time.Second
)

// Assignments is every deployment placed in dns's region (manifests.Views).
type Assignments interface {
	Assigned(ctx context.Context) ([]manifests.Assignment, error)
}

// region is the deployments placed in dns's region and their compiled projects:
// whose zones every dns node of the region serves.
type region struct {
	assigned Assignments
	projects zone.Projects
}

// reporting is what dns tells placement: the zones it holds, the queries it is
// answering, and where clients reach it. It refuses nothing for want of room. The
// zones are the cloud's own and those the deployments placed in its region declare,
// every one of which each dns node serves.
type reporting struct {
	s      *Service
	h      service.Host
	cloud  []string
	region region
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
	if r.region.assigned != nil && r.region.projects != nil {
		ctx, cancel := context.WithTimeout(context.Background(), zonesWithin)
		defer cancel()
		// A region whose deployments cannot be listed reports the cloud's zones alone,
		// and the next report tries again.
		if assigned, err := r.region.assigned.Assigned(ctx); err == nil {
			for _, d := range assigned {
				proj, _, err := r.region.projects.At(ctx, manifests.Deployment{Project: d.Project, Environment: d.Environment})
				if err != nil {
					continue
				}
				for _, z := range proj.Zones() {
					held[z.Fqdn] = true
				}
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
func (s *Service) reportTo(h service.Host, advice *placements.Client, cloud []string, in region) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		advice.Reporting(ctx, Name, reportEvery, reporting{s: s, h: h, cloud: cloud, region: in})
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
