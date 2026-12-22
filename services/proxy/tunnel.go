package proxy

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/taubyte/tau/pkg/specs"
)

// A connection ends when one end hangs up. The proxy ends it sooner when the proxy
// says so, after a quiet spell (`lifetime/idle`) or at an age (`lifetime/max`), and
// when the proxy's deployment no longer declares it: a tunnel with nothing behind it
// is not kept open. Moving a proxy to other nodes ends nothing, since a connection
// that reached this one is served here to its end.

// tunnel is one connection carried to its workload, and what ends it.
type tunnel struct {
	from, to net.Conn
	idle     time.Duration
	// last is when a byte last crossed either way, in nanoseconds since start.
	last  atomic.Int64
	start time.Time

	mu     sync.Mutex
	ended  bool
	timers []*time.Timer
}

func newTunnel(from, to net.Conn, life specs.Lifetime) *tunnel {
	t := &tunnel{from: from, to: to, start: time.Now()}
	t.mu.Lock()
	defer t.mu.Unlock()
	if life.Idle != nil && *life.Idle > 0 {
		t.idle = *life.Idle
		t.timers = append(t.timers, time.AfterFunc(t.idle, t.quiet))
	}
	if life.Max != nil && *life.Max > 0 {
		t.timers = append(t.timers, time.AfterFunc(*life.Max, t.end))
	}
	return t
}

// ends is the two connections to splice, watched for traffic when idleness ends one.
func (t *tunnel) ends() (net.Conn, net.Conn) {
	if t.idle == 0 {
		return t.from, t.to
	}
	return watched{Conn: t.from, t: t}, watched{Conn: t.to, t: t}
}

// quiet ends the tunnel if nothing crossed it for its idle timeout, and otherwise
// looks again once that long has passed since the last byte.
func (t *tunnel) quiet() {
	t.mu.Lock()
	since := time.Since(t.start) - time.Duration(t.last.Load())
	if since < t.idle {
		if !t.ended {
			t.timers[0].Reset(t.idle - since)
		}
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	t.end()
}

// end closes both connections, which ends their splice, once.
func (t *tunnel) end() {
	t.mu.Lock()
	if t.ended {
		t.mu.Unlock()
		return
	}
	t.ended = true
	for _, timer := range t.timers {
		timer.Stop()
	}
	t.mu.Unlock()
	t.from.Close()
	t.to.Close()
}

// watched is one end of a tunnel whose reads say when a byte last crossed it.
type watched struct {
	net.Conn
	t *tunnel
}

func (w watched) Read(p []byte) (int, error) {
	n, err := w.Conn.Read(p)
	if n > 0 {
		w.t.last.Store(int64(time.Since(w.t.start)))
	}
	return n, err
}

// CloseWrite half-closes where the connection can, so watching one never turns a
// client's end of sending into the end of its answer.
func (w watched) CloseWrite() error {
	if c, ok := w.Conn.(interface{ CloseWrite() error }); ok {
		return c.CloseWrite()
	}
	return errors.ErrUnsupported
}

// carrying is the tunnels open through one proxy, and the proxy they belong to.
type carrying struct {
	bind Bind
	open map[*tunnel]struct{}
}

// opened records t as carried through b's proxy, and answers what forgets it.
func (s *Service) opened(b Bind, t *tunnel) func() {
	key := b.Key()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.tunnels[key]
	if !ok {
		c = &carrying{bind: b, open: map[*tunnel]struct{}{}}
		s.tunnels[key] = c
	}
	c.open[t] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(c.open, t)
		if len(c.open) == 0 && s.tunnels[key] == c {
			delete(s.tunnels, key)
		}
	}
}

// endGone ends the tunnels of every proxy whose deployment no longer declares it,
// whether or not this node still listens for it. A deployment that cannot be read
// ends nothing.
func (s *Service) endGone(ctx context.Context) {
	s.mu.Lock()
	binds := make([]Bind, 0, len(s.tunnels))
	for _, c := range s.tunnels {
		binds = append(binds, c.bind)
	}
	s.mu.Unlock()

	for _, b := range binds {
		if _, _, _, _, err := s.resource(ctx, b); err == nil || !gone(err) {
			continue
		}
		s.mu.Lock()
		var ending []*tunnel
		if c, ok := s.tunnels[b.Key()]; ok {
			for t := range c.open {
				ending = append(ending, t)
			}
		}
		s.mu.Unlock()
		for _, t := range ending {
			t.end()
		}
	}
}
