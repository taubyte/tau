package rpc

import (
	"context"
	"errors"
	"net"

	gostream "github.com/libp2p/go-libp2p-gostream"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// ListenConns is every conn opened to h on id, for a protocol that speaks over the
// conn itself rather than HTTP/2: libp2p streams, and on a Self host the node's own,
// in memory. Close releases both.
func ListenConns(h host.Host, id protocol.ID) (net.Listener, error) {
	l, err := gostream.Listen(h, id)
	if err != nil {
		return nil, err
	}
	sh, ok := h.(*selfHost)
	if !ok {
		return l, nil
	}
	self, err := sh.listen(id)
	if err != nil {
		return nil, errors.Join(err, l.Close())
	}
	b := &both{selfListener: self, libp2p: l, from: make(chan accepted)}
	go b.pump()
	return b, nil
}

// DialConn is a conn to p on id: in memory when p is a Self host's own id, a libp2p
// stream otherwise.
func DialConn(ctx context.Context, h host.Host, p peer.ID, id protocol.ID) (net.Conn, error) {
	if s, ok := h.(*selfHost); ok && p == h.ID() {
		return s.dial(ctx, id)
	}
	return gostream.Dial(ctx, h, p, id)
}

// both is a protocol's libp2p listener and its route to the node itself, accepted as
// one.
type both struct {
	*selfListener
	libp2p net.Listener
	from   chan accepted
}

type accepted struct {
	conn net.Conn
	err  error
}

// pump hands on what libp2p accepts, until it fails or both closes.
func (b *both) pump() {
	for {
		c, err := b.libp2p.Accept()
		select {
		case b.from <- accepted{c, err}:
		case <-b.done:
			if c != nil {
				c.Close()
			}
			return
		}
		if err != nil {
			return
		}
	}
}

func (b *both) Accept() (net.Conn, error) {
	select {
	case c := <-b.conns:
		return c, nil
	case a := <-b.from:
		return a.conn, a.err
	case <-b.done:
		return nil, net.ErrClosed
	}
}

func (b *both) Close() error { return errors.Join(b.selfListener.Close(), b.libp2p.Close()) }

func (b *both) Addr() net.Addr { return b.libp2p.Addr() }
