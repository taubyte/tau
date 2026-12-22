package proxy

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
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
	// A SOCKET IS PLACED UNDER ITS SRV ID, which dns answers its port at, and under
	// every name it is resolved by, which dns answers its addresses for.
	for _, sock := range held {
		if sock.ID != "" {
			out.Placements = append(out.Placements, placementOf(sock, sock.ID))
		}
		for _, name := range sock.Names {
			out.Placements = append(out.Placements, placementOf(sock, name))
		}
	}
	return out
}

func placementOf(sock Socket, resource string) placements.Placement {
	return placements.Placement{Resource: resource, Port: int(sock.Port), Protocol: sock.Protocol, Transport: sock.Transport}
}

// Handling is how many connections this proxy is carrying now.
func (s *Service) Handling() uint64 { return uint64(max(0, s.handling.Load())) }

// reportTo runs the proxy's report to placement until the proxy closes.
func (s *Service) reportTo(h service.Host, client *placements.Client) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Reporting(ctx, proxyclient.Name, reportEvery, reporting{s: s, h: h, ports: ports()})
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
