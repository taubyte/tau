package proxy

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Real sockets: a refused connection is closed with nothing written, which a counter
// assertion would not notice.

// limited is a proxy whose rate_limit block says what the test needs.
func limited(t *testing.T, block string) (*proxied, Socket, *workers) {
	t.Helper()

	res := servable()
	res.rateLimit = "rate_limit:\n" + block

	w := &workers{said: "pong:"}
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, res, w)
	return s, socketOf(t, s, pgwire()), w
}

// source is the n-th address a test dials from. The limits count per source, so each
// run of a step dials from one of its own and starts with a budget no other run used.
func source(n int) *net.TCPAddr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, byte(1+n))}
}

// dial opens one connection and reports whether it was carried — a refused one
// is closed with nothing written, which is all a raw socket can say.
func dial(t *testing.T, sock Socket) bool {
	t.Helper()
	return dialFrom(t, sock, nil)
}

func dialFrom(t *testing.T, sock Socket, from *net.TCPAddr) bool {
	t.Helper()

	c := open(t, sock, from)
	c.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.Write([]byte("ping")); err != nil {
		return false
	}
	c.(*net.TCPConn).CloseWrite()

	buf := make([]byte, 16)
	n, _ := c.Read(buf)
	return n > 0
}

// open is a connection to sock from from, held until the test ends.
func open(t *testing.T, sock Socket, from *net.TCPAddr) net.Conn {
	t.Helper()

	d := net.Dialer{Timeout: 2 * time.Second}
	if from != nil {
		d.LocalAddr = from
	}
	c, err := d.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(sock.Port))))
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

func TestConnectionsPerMinuteAreEnforced(t *testing.T) {
	s, sock, _ := limited(t, "    connections_per_minute: 60\n    burst: 2\n")

	s.trials(t, func(r trial) {
		from := source(r.n)
		first, second := dialFrom(t, sock, from), dialFrom(t, sock, from)
		third := dialFrom(t, sock, from)
		if r.faulted() {
			return
		}
		require.True(t, first, "the first is within the burst")
		require.True(t, second, "and so is the second")
		require.False(t, third, "the third is refused with nothing written")
	})
}

func TestConcurrentConnectionsAreEnforcedWhereARateWouldNot(t *testing.T) {
	s, sock, _ := limited(t, "    concurrent: 2\n")

	s.trials(t, func(r trial) {
		from := source(r.n)
		var held []net.Conn
		for range 2 {
			held = append(held, open(t, sock, from))
		}
		defer func() {
			for _, c := range held {
				c.Close()
			}
		}()

		// The two above are open and idle; nothing has arrived quickly enough for
		// any rate to matter.
		if !r.until(t, func() bool { return !dialFrom(t, sock, from) }, 2*time.Second,
			"a third is refused while two are held") {
			return
		}

		held[0].Close()
		r.until(t, func() bool { return dialFrom(t, sock, from) }, 2*time.Second,
			"and a closed one gives its slot back")
	})
}

func TestAProxyWithNoRateLimitBlockRefusesNothing(t *testing.T) {
	w := &workers{said: "pong:"}
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), w)
	sock := socketOf(t, s, pgwire())

	for range 20 {
		require.True(t, intact(t, s, func() bool { return dial(t, sock) }, func(bool) {}))
	}
}

func TestASweepPicksUpAnEditedLimit(t *testing.T) {
	res := servable()
	res.rateLimit = "rate_limit:\n    concurrent: 1\n"

	c := newCloud(t, res, &workers{said: "pong:"})
	c.placing(t)
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	c.carry(s, pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	sock := s.Serving()[0]

	s.trials(t, func(r trial) {
		from := source(r.n)
		if r.n > 0 {
			res.rateLimit = "rate_limit:\n    concurrent: 1\n"
			c.deploy(t, res)
		}

		held := open(t, sock, from)
		defer held.Close()

		if !r.until(t, func() bool { return !dialFrom(t, sock, from) }, 2*time.Second,
			"one is held and one is all that is allowed") {
			return
		}

		// The author raises it and deploys. Nothing re-binds; a sweep re-reads the
		// resource it is already serving.
		res.rateLimit = "rate_limit:\n    concurrent: 4\n"
		c.deploy(t, res)

		r.until(t, func() bool { return dialFrom(t, sock, from) }, 5*time.Second,
			"the new ceiling is in force")
	})
	require.Equal(t, []Socket{sock}, s.Serving(), "on the socket it already had")
}
