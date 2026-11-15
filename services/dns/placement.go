package dns

import (
	"context"
	"errors"

	"github.com/taubyte/tau/pkg/stats"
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
