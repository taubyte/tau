package proxy

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	placements "github.com/taubyte/tau/services/placement"
)

// reportEvery is how often a proxy reports itself to placement.
const reportEvery = 10 * time.Second

// portRange is where the kernel's ephemeral ports are listed, which is where a
// proxy's listeners land, and the range Linux uses when it cannot be read.
const (
	portRange             = "/proc/sys/net/ipv4/ip_local_port_range"
	defaultLow, defaultHi = 32768, 60999
)

// ports is how many ephemeral ports the kernel hands out.
func ports() int {
	b, err := os.ReadFile(portRange)
	if err == nil {
		if f := strings.Fields(string(b)); len(f) == 2 {
			lo, errLo := strconv.Atoi(f[0])
			hi, errHi := strconv.Atoi(f[1])
			if errLo == nil && errHi == nil && hi >= lo {
				return hi - lo + 1
			}
		}
	}
	return defaultHi - defaultLow + 1
}

// reporting is what a proxy tells placement: each socket it accepts connections
// on, the ports in use, with where a client connects; its room, the share of the
// node's ephemeral ports still free, as far as its own listeners use them; the
// connections it is carrying; and where clients reach it.
type reporting struct {
	s     *Service
	h     service.Host
	ports int
}

func (r reporting) Report() placements.Report {
	held := r.s.Serving()
	out := placements.Report{
		Room:      max(0, 1-float64(len(held))/float64(r.ports)),
		Handling:  r.s.Handling(),
		Addresses: peer.ClientAddresses(r.h.Peer().Host()),
	}
	for _, sock := range held {
		out.Placements = append(out.Placements, placements.Placement{Resource: sock.Host, Port: int(sock.Port), Protocol: sock.Protocol, Transport: sock.Transport})
	}
	return out
}

// Handling is how many connections this proxy is carrying now.
func (s *Service) Handling() uint64 { return uint64(max(0, s.handling.Load())) }

// Carrier is placement as a proxy asks it whether to carry a listener (D9).
// *services/placement.Client is one.
type Carrier interface {
	Carrying(ctx context.Context, service, resource string, self libp2ppeer.ID) (bool, error)
}

// carries is whether this proxy should listen for b: whether placement has it
// among the proxies that should carry b's name, which start at one and grow with
// load. With no placement to ask, or a name it cannot tell, it listens, as every
// proxy did before placement decided.
func (s *Service) carries(ctx context.Context, b Bind) bool {
	if s.carrier == nil {
		return true
	}
	proj, r, id, err := s.resource(ctx, b)
	if err != nil {
		return true
	}
	host := s.socketOf(proj, r, id, b.Name).Host
	if host == "" {
		return true
	}
	ok, err := s.carrier.Carrying(ctx, Name, host, s.self)
	return err != nil || ok
}

// reportTo runs the proxy's report to placement until the proxy closes, and asks it
// which listeners to carry.
func (s *Service) reportTo(h service.Host) {
	client := placements.NewClient(h)
	s.carrier, s.self = client, h.Peer().ID()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Reporting(ctx, Name, reportEvery, reporting{s: s, h: h, ports: ports()})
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
