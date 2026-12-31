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

// A connection the network fails ends early: how long one lived is asserted of a run
// the network did not fault.

func TestAQuietConnectionEndsAfterItsIdleTimeout(t *testing.T) {
	s, l, _ := serve(t, living("idle: 200ms"), &workers{})

	s.trials(t, func(r trial) {
		c, opened := dialed(t, l)
		require.True(t, ended(t, c, 5*time.Second), "a quiet connection was kept open")
		if r.faulted() {
			return
		}
		require.GreaterOrEqual(t, time.Since(opened), 200*time.Millisecond)
	})
}

func TestAConnectionWithNoLifetimeIsKeptWhileQuiet(t *testing.T) {
	s, l, _ := serve(t, servable(), &workers{})

	s.trials(t, func(r trial) {
		c, _ := dialed(t, l)
		kept := !ended(t, c, 500*time.Millisecond)
		if r.faulted() {
			return
		}
		require.True(t, kept, "nothing said to end it")
	})
}

// Traffic either way keeps a connection alive past its idle timeout.
func TestABusyConnectionOutlivesItsIdleTimeout(t *testing.T) {
	s, l, _ := serve(t, living("idle: 200ms"), &workers{said: "pong:"})

	s.trials(t, func(r trial) {
		c, opened := dialed(t, l)
		for range 8 {
			if _, err := c.Write([]byte("x")); err != nil {
				require.True(t, r.faulted(), "a busy connection ended with no fault on the proxy's streams: %v", err)
				return
			}
			time.Sleep(75 * time.Millisecond)
		}
		require.Greater(t, time.Since(opened), 500*time.Millisecond)
		c.(*net.TCPConn).CloseWrite()
		require.NoError(t, c.SetReadDeadline(time.Now().Add(2*time.Second)))
		got, err := io.ReadAll(c)
		if r.faulted() {
			prefixOf(t, "pong:xxxxxxxx")(string(got))
			return
		}
		require.NoError(t, err)
		require.Equal(t, "pong:xxxxxxxx", string(got), "the answer still came back")
	})
}

func TestAConnectionEndsAtItsMaxLifetimeHoweverBusy(t *testing.T) {
	s, l, _ := serve(t, living("max: 300ms"), &workers{said: "pong:"})

	s.trials(t, func(r trial) {
		c, opened := dialed(t, l)

		stop := make(chan struct{})
		defer close(stop)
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
		if r.faulted() {
			return
		}
		require.GreaterOrEqual(t, time.Since(opened), 300*time.Millisecond)
	})
}

// A CONNECTION THROUGH A PROXY ITS DEPLOYMENT DROPPED IS ENDED: nothing is kept open
// with nothing behind it.
func TestAConnectionEndsWhenItsDeploymentDropsTheProxy(t *testing.T) {
	c := newCloud(t, servable(), &workers{})
	s, _ := c.proxy(t, Config{})
	l := accepting(t, s)

	s.trials(t, func(r trial) {
		if r.n > 0 {
			c.publish(t, servable())
			require.Eventually(t, func() bool {
				_, _, _, _, err := s.resource(t.Context(), pgwire())
				return err == nil
			}, 5*time.Second, 10*time.Millisecond, "the proxy never read it declared again")
		}

		// A run the network faulted let go of its connection, which is counted until
		// the proxy has let go of it too.
		require.Eventually(t, func() bool { return s.handling.Load() == 0 }, 10*time.Second, 10*time.Millisecond, "an earlier run's connection was never let go")
		conn, _ := dialed(t, l)
		defer conn.Close()
		// While the network carries it, a connection to a declared proxy is held.
		if !r.until(t, func() bool { return s.handling.Load() == 1 }, 5*time.Second, "it was never carried") {
			return
		}
		kept := !ended(t, conn, 200*time.Millisecond)
		if r.faulted() {
			return
		}
		require.True(t, kept, "carried while the proxy is declared")

		c.publish(t, nil)
		require.True(t, ended(t, conn, 5*time.Second), "the connection outlived its proxy")
		require.Eventually(t, func() bool { return s.handling.Load() == 0 }, 5*time.Second, 10*time.Millisecond)
	})
}
