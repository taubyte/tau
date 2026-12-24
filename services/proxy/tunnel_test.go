package proxy

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func living(life string) *declared {
	d := servable()
	d.lifetime = "lifetime:\n    " + life + "\n"
	return d
}

// dialed is a connection to l, and the time it was opened: before the dial, since the
// proxy can accept, and start its clocks, before the dial returns here.
func dialed(t *testing.T, l net.Listener) (net.Conn, time.Time) {
	t.Helper()
	opened := time.Now()
	c, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c, opened
}

// ended is whether the far end closed c within wait, rather than staying silent.
func ended(t *testing.T, c net.Conn, wait time.Duration) bool {
	t.Helper()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(wait)))
	_, err := io.ReadAll(c)
	return !errors.Is(err, os.ErrDeadlineExceeded)
}

func TestAQuietConnectionEndsAfterItsIdleTimeout(t *testing.T) {
	l, _ := serve(t, living("idle: 200ms"), &workers{})
	c, opened := dialed(t, l)

	require.True(t, ended(t, c, 5*time.Second), "a quiet connection was kept open")
	require.GreaterOrEqual(t, time.Since(opened), 200*time.Millisecond)
}

func TestAConnectionWithNoLifetimeIsKeptWhileQuiet(t *testing.T) {
	l, _ := serve(t, servable(), &workers{})
	c, _ := dialed(t, l)

	require.False(t, ended(t, c, 500*time.Millisecond), "nothing said to end it")
}

// Traffic either way keeps a connection alive past its idle timeout.
func TestABusyConnectionOutlivesItsIdleTimeout(t *testing.T) {
	l, _ := serve(t, living("idle: 200ms"), &workers{said: "pong:"})
	c, opened := dialed(t, l)

	for range 8 {
		_, err := c.Write([]byte("x"))
		require.NoError(t, err)
		time.Sleep(75 * time.Millisecond)
	}
	require.Greater(t, time.Since(opened), 500*time.Millisecond)
	require.NoError(t, c.(*net.TCPConn).CloseWrite())
	require.NoError(t, c.SetReadDeadline(time.Now().Add(2*time.Second)))
	got, err := io.ReadAll(c)
	require.NoError(t, err)
	require.Equal(t, "pong:xxxxxxxx", string(got), "the answer still came back")
}

func TestAConnectionEndsAtItsMaxLifetimeHoweverBusy(t *testing.T) {
	l, _ := serve(t, living("max: 300ms"), &workers{said: "pong:"})
	c, opened := dialed(t, l)

	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				if _, err := c.Write([]byte("x")); err != nil {
					return
				}
			}
		}
	}()
	require.True(t, ended(t, c, 5*time.Second), "a busy connection outlived its max lifetime")
	require.GreaterOrEqual(t, time.Since(opened), 300*time.Millisecond)
}

// A CONNECTION THROUGH A PROXY ITS DEPLOYMENT DROPPED IS ENDED: nothing is kept open
// with nothing behind it.
func TestAConnectionEndsWhenItsDeploymentDropsTheProxy(t *testing.T) {
	c := newCloud(t, servable(), &workers{})
	s, _ := c.proxy(t, Config{})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.Accept(t.Context(), l, pgwire()))
	conn, _ := dialed(t, l)
	require.Eventually(t, func() bool { return s.handling.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
	require.False(t, ended(t, conn, 200*time.Millisecond), "carried while the proxy is declared")

	c.publish(t, nil)
	require.True(t, ended(t, conn, 5*time.Second), "the connection outlived its proxy")
	require.Eventually(t, func() bool { return s.handling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
}
