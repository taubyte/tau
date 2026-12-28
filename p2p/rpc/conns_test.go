package rpc_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
)

const connsProtocol = protocol.ID("/tau/test/conns/v1")

// route is a listener for raw conns and the host a dial to it comes from.
type route struct {
	name     string
	listener net.Listener
	from     host.Host
	to       peer.ID
}

// routes is each way a node reaches a raw conn: over a libp2p stream to another
// node, and to itself.
func routes(t *testing.T) []route {
	t.Helper()
	server, client := twoHosts(t)
	there := listenConns(t, rpc.Self(server))
	self := rpc.Self(newHost(t))
	here := listenConns(t, self)
	return []route{
		{name: "another node", listener: there, from: client, to: server.ID()},
		{name: "itself", listener: here, from: self, to: self.ID()},
	}
}

func listenConns(t *testing.T, h host.Host) net.Listener {
	t.Helper()
	l, err := rpc.ListenConns(h, connsProtocol)
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	return l
}

func (r route) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := rpc.DialConn(t.Context(), r.from, r.to, connsProtocol)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

type halfCloser interface {
	CloseWrite() error
	CloseRead() error
}

var errWhole = errors.New("the conn closes only whole")

// halves is c, either way of which ends on its own.
func halves(c net.Conn) (halfCloser, error) {
	if h, ok := c.(halfCloser); ok {
		return h, nil
	}
	return nil, fmt.Errorf("%T: %w", c, errWhole)
}

func halvesOf(t *testing.T, c net.Conn) halfCloser {
	t.Helper()
	h, err := halves(c)
	require.NoError(t, err)
	return h
}

// readsToTheEnd accepts one conn, reads it to its end, answers with what it read,
// and ends its own side.
func readsToTheEnd(l net.Listener) <-chan error {
	done := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		read, err := io.ReadAll(c)
		if err != nil {
			done <- err
			return
		}
		if _, err := fmt.Fprintf(c, "read to the end: %s", read); err != nil {
			done <- err
			return
		}
		h, err := halves(c)
		if err == nil {
			err = h.CloseWrite()
		}
		done <- err
	}()
	return done
}

// A CONN ENDS EACH WAY ON ITS OWN, to the node itself as to another: a dialer done
// sending is still answered, by a server that read to the end of the request.
func TestAConnEndsEachWayOnItsOwn(t *testing.T) {
	for _, r := range routes(t) {
		t.Run(r.name, func(t *testing.T) {
			served := readsToTheEnd(r.listener)
			c := r.dial(t)
			_, err := c.Write([]byte("ping"))
			require.NoError(t, err)
			require.NoError(t, halvesOf(t, c).CloseWrite())

			got, err := io.ReadAll(c)
			require.NoError(t, err)
			require.Equal(t, "read to the end: ping", string(got))
			require.NoError(t, <-served)
		})
	}
}

// A conn that stops reading still sends.
func TestAConnThatStopsReadingStillSends(t *testing.T) {
	for _, r := range routes(t) {
		t.Run(r.name, func(t *testing.T) {
			accepted := make(chan net.Conn, 1)
			go func() {
				c, err := r.listener.Accept()
				if err == nil {
					accepted <- c
				}
				close(accepted)
			}()
			c := r.dial(t)
			h := halvesOf(t, c)
			require.NoError(t, h.CloseRead())
			_, err := c.Read(make([]byte, 1))
			require.Error(t, err)
			require.NotErrorIs(t, err, io.EOF, "a conn that stopped reading reads as one that ended")

			sent := make(chan error, 1)
			go func() {
				_, err := c.Write([]byte("ping"))
				if err == nil {
					err = h.CloseWrite()
				}
				sent <- err
			}()
			s, ok := <-accepted
			require.True(t, ok, "nothing was accepted")
			defer s.Close()
			read, err := io.ReadAll(s)
			require.NoError(t, err)
			require.Equal(t, "ping", string(read))
			require.NoError(t, <-sent)
		})
	}
}

// A conn that could not be opened never reached the service, so a caller may look
// elsewhere, as for a call; one given up by its caller is the caller's.
func TestAConnThatCouldNotBeOpenedIsUnreached(t *testing.T) {
	from, nowhere := newHost(t), newHost(t)

	_, err := rpc.DialConn(t.Context(), from, nowhere.ID(), connsProtocol)
	require.Error(t, err)
	require.True(t, rpc.Unreached(err), "a stream no peer took was taken for an answer: %v", err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = rpc.DialConn(ctx, from, nowhere.ID(), connsProtocol)
	require.Error(t, err)
	require.False(t, rpc.Unreached(err), "a dial its caller gave up on was taken for one no peer took")
}
