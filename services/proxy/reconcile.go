package proxy

import (
	"context"
	"errors"
	"time"

	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Placement says which proxy resources this proxy carries (D9), and manifests what
// each one is now: the proxy caches both answers, and a sweep runs when either tells
// it one changed, comparing them with what this proxy serves: one step a test can
// call, and a loop that calls it. The loop also sweeps on an interval, which
// converges after a missed change.
//
// Placement may have several proxies carry one proxy resource, so an SRV answer has
// more than one target. A proxy placement no longer has it carry stops listening.

// Listeners is what placement has this proxy carry, in the terms Serve takes.
type Listeners interface {
	Listeners(ctx context.Context) ([]Bind, error)
}

// DefaultSweep is how often this node compares what it serves to what placement
// has it carry when nothing told it to, which bounds how late a missed change is
// noticed.
const DefaultSweep = 10 * time.Second

// Sweep ends the connections of every proxy its deployment no longer declares, serves
// every proxy placement has this proxy carry and stops the ones it no longer does. It
// reports how many listeners it started. An unservable proxy is retried by the next
// sweep, and reported once per reason. While placement cannot be asked, what is
// served stays served.
func (s *Service) Sweep(ctx context.Context) int {
	s.endGone(ctx)
	if s.reach.listeners == nil {
		return 0
	}

	held, err := s.reach.listeners.Listeners(ctx)
	if err != nil {
		if !s.refused("", err) {
			log.Warnf("proxy: placement cannot say which proxies this one carries: %s", err)
		}
		return 0
	}
	s.forget("")

	// A connection that reaches a proxy is served whatever placement says of it;
	// which proxies clients are sent to is placement's advice to dns (D9).
	wanted := make(map[string]Bind, len(held))
	for _, b := range held {
		wanted[b.Key()] = b
	}
	s.stopUnheld(wanted)

	var started int
	for key, b := range wanted {
		if s.holds(key) {
			s.follow(ctx, key, b)
			continue
		}
		if _, err := s.Serve(ctx, b); err != nil {
			// One its deployment dropped is not refused: placement stops assigning it.
			if !gone(err) && !s.refused(key, err) {
				s.warn("proxy: %s is not served: %s", key, err)
			}
			continue
		}
		s.forget(key)
		started++
	}
	return started
}

// Run sweeps until the context is done. It is the whole of this service's
// lifecycle: the listeners it opens are closed by Close.
func (s *Service) Run(ctx context.Context) {
	every := s.cfg.Sweep
	if every <= 0 {
		every = DefaultSweep
	}

	t := time.NewTicker(every)
	defer t.Stop()

	s.Sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.told:
		}
		s.Sweep(ctx)
	}
}

// told is a sweep asked for now: placement or manifests told this proxy something it
// read changed. It holds one ask, which a sweep not yet begun answers whole.
type told chan struct{}

func (t told) Changed() {
	select {
	case t <- struct{}{}:
	default:
	}
}

func (s *Service) holds(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.served[key]
	return ok
}

// stopUnheld closes the listeners for proxies this node no longer holds.
func (s *Service) stopUnheld(wanted map[string]Bind) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for key, b := range s.served {
		if _, still := wanted[key]; still {
			continue
		}
		b.listener.Close()
		delete(s.served, key)
		delete(s.refusals, key)
	}
}

// refused says whether this proxy has already been reported as unservable with this
// same reason, and records it if not. A new reason is reported.
func (s *Service) refused(key string, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	said := err.Error()
	if s.refusals[key] == said {
		return true
	}
	s.refusals[key] = said
	return false
}

func (s *Service) forget(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refusals, key)
}

// gone is a proxy its deployment no longer declares in this region.
func gone(err error) bool {
	return errors.Is(err, manifests.ErrNotPublished) || errors.Is(err, manifests.ErrNoView) || errors.Is(err, specs.ErrNotFound)
}

// follow keeps a proxy it serves in step with its deployment, read through manifests,
// which tells this node when it changes. One its deployment no longer declares here
// is dropped. One whose socket or TLS changed is drained, its connections carried to
// their end, and served again as placement assigns it, here or on another proxy. Any
// other change is taken where it stands: a connection reads its forward, router and
// transformers as it arrives, and its limits are read here. A deployment that cannot
// be read leaves it as it is.
func (s *Service) follow(ctx context.Context, key string, b Bind) {
	proj, hosts, r, id, err := s.resource(ctx, b)
	if err != nil && !gone(err) {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	held, ok := s.served[key]
	if !ok {
		return
	}
	if err == nil {
		sock := s.socketOf(proj, hosts, r, id, b.Name)
		if now := bindingOf(sock, r); held.binding == (binding{}) || held.binding == now {
			held.limits = limitsOf(r)
			if held.binding != (binding{}) {
				held.socket.Names = sock.Names
			}
			return
		}
	}
	held.listener.Close()
	delete(s.served, key)
	delete(s.refusals, key)
}
