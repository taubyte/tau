package rpc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// A node cannot dial itself: libp2p refuses a dial to its own peer id before any
// transport is asked. Self is the route a node takes to its own protocols instead. A
// client opened from a Self host to that host's own id is carried over an in-memory
// conn to the server Listen started there: the same HTTP/2, the same handler, the
// caller named as the node itself. A generated client then reaches a service on its
// own node the way it reaches one on any other.

// ErrNotServedHere is a call to this node on a protocol it does not listen on.
var ErrNotServedHere = errors.New("this node does not serve the protocol")

// Self is h, able to reach itself. A host that already is one is returned as it is.
func Self(h host.Host) host.Host {
	if s, ok := h.(*selfHost); ok {
		return s
	}
	return &selfHost{Host: h}
}

// Serves is whether h reaches itself on id: h is a Self, and Listen serves id on it.
func Serves(h host.Host, id protocol.ID) bool {
	s, ok := h.(*selfHost)
	return ok && s.listening(id) != nil
}

type selfHost struct {
	host.Host
	mu     sync.Mutex
	served map[protocol.ID]*selfListener
}

func (s *selfHost) listening(id protocol.ID) *selfListener {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.served[id]
}

func (s *selfHost) listen(id protocol.ID) (*selfListener, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, taken := s.served[id]; taken {
		return nil, fmt.Errorf("listening on %s: %w", id, ErrProtocolTaken)
	}
	if s.served == nil {
		s.served = map[protocol.ID]*selfListener{}
	}
	l := &selfListener{on: s, id: id, conns: make(chan net.Conn), done: make(chan struct{})}
	s.served[id] = l
	return l, nil
}

func (s *selfHost) forget(l *selfListener) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.served[l.id] == l {
		delete(s.served, l.id)
	}
}

// dial is a conn to this node's own server on id.
func (s *selfHost) dial(ctx context.Context, id protocol.ID) (net.Conn, error) {
	l := s.listening(id)
	if l == nil {
		return nil, unreached{fmt.Errorf("%s: %w", id, ErrNotServedHere)}
	}
	client, server := selfPipe(s.ID())
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		err := unreached{fmt.Errorf("%s: %w", id, ErrNotServedHere)}
		return nil, errors.Join(err, client.Close(), server.Close())
	case <-ctx.Done():
		return nil, errors.Join(ctx.Err(), client.Close(), server.Close())
	}
}

// selfListener is the server's end of the route: the conns this node opens to itself
// on one protocol.
type selfListener struct {
	on     *selfHost
	id     protocol.ID
	conns  chan net.Conn
	done   chan struct{}
	closed sync.Once
}

func (l *selfListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *selfListener) Close() error {
	l.closed.Do(func() {
		close(l.done)
		l.on.forget(l)
	})
	return nil
}

func (l *selfListener) Addr() net.Addr { return selfAddr{l.on.ID()} }

// selfAddr is the node itself, as the far end of a conn it opened to itself.
type selfAddr struct{ id peer.ID }

func (selfAddr) Network() string  { return "self" }
func (a selfAddr) String() string { return a.id.String() }

// selfConn is one end of a conn this node opened to itself, which names the node as
// the far end. It is a pipe each way, so either way ends on its own, as a libp2p
// stream's does: a dialer done sending is still waiting for its answer.
type selfConn struct {
	in, out net.Conn
	from    peer.ID
}

// selfPipe is both ends of a conn the node from opened to itself, in one allocation.
func selfPipe(from peer.ID) (*selfConn, *selfConn) {
	ends := new([2]selfConn)
	ends[0].in, ends[1].out = net.Pipe()
	ends[1].in, ends[0].out = net.Pipe()
	ends[0].from, ends[1].from = from, from
	return &ends[0], &ends[1]
}

func (c *selfConn) Read(b []byte) (int, error)  { return c.in.Read(b) }
func (c *selfConn) Write(b []byte) (int, error) { return c.out.Write(b) }

// CloseWrite ends what this end sends: the far end reads to the end of it, and can
// still answer.
func (c *selfConn) CloseWrite() error { return c.out.Close() }

// CloseRead stops this end reading, and the far end's writes fail from then on.
func (c *selfConn) CloseRead() error { return c.in.Close() }

func (c *selfConn) Close() error { return errors.Join(c.in.Close(), c.out.Close()) }

func (c *selfConn) LocalAddr() net.Addr  { return c.in.LocalAddr() }
func (c *selfConn) RemoteAddr() net.Addr { return c.in.RemoteAddr() }

func (c *selfConn) SetDeadline(t time.Time) error {
	return errors.Join(c.in.SetReadDeadline(t), c.out.SetWriteDeadline(t))
}

func (c *selfConn) SetReadDeadline(t time.Time) error  { return c.in.SetReadDeadline(t) }
func (c *selfConn) SetWriteDeadline(t time.Time) error { return c.out.SetWriteDeadline(t) }

func (c *selfConn) RemotePeerID() peer.ID { return c.from }
