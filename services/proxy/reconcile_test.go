package proxy

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweeping is a proxy sweeping on its own, in a cloud deploying res, placed in its
// region when placed says so.
func sweeping(t *testing.T, res map[string]any, placed bool) (*Service, *cloud, *warnings) {
	t.Helper()
	c := newCloud(t, res, &workers{})
	if placed {
		c.place(t, res)
	}
	s, said := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	return s, c, said
}

// sweeps is n more sweeps, each starting nothing.
func sweeps(t *testing.T, s *Service, n int) {
	t.Helper()
	for range n {
		require.Zero(t, s.Sweep(t.Context()))
	}
}

func listening(t *testing.T, port uint16) bool {
	t.Helper()
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))), time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func TestASweepServesWhatIsHeldExactlyOnce(t *testing.T) {
	s, _, said := sweeping(t, servable(), true)

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond, "a sweep starts it")
	first := s.Serving()

	sweeps(t, s, 3)
	require.Equal(t, first, s.Serving(), "and the sweeps after it bind nothing again")
	require.Zero(t, said.len(), "nor find anything to say")
}

func TestAProxyNoLongerHeldIsClosed(t *testing.T) {
	s, c, _ := sweeping(t, servable(), true)

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port
	require.True(t, listening(t, port))

	c.withdraw(t, servable())
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "and it is published nowhere")
	require.False(t, listening(t, port), "the socket is gone")
}

func TestAProxyDeployedBetweenSweepsIsPickedUp(t *testing.T) {
	s, c, _ := sweeping(t, servable(), false)

	sweeps(t, s, 2)
	require.Empty(t, s.Serving())

	c.place(t, servable())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
}

func TestAnUnservableProxyIsReportedOnceAndRetriedForever(t *testing.T) {
	res := servable()
	res["tls"] = map[string]any{"mode": "terminate"}
	s, _, said := sweeping(t, res, true)

	require.Eventually(t, func() bool { return said.len() == 1 }, 5*time.Second, 5*time.Millisecond)
	sweeps(t, s, 5)
	require.Equal(t, 1, said.len(), "the same refusal about the same resource is said once")
	require.Empty(t, s.Serving())
}

func TestASweepWithNoDeploymentsDoesNothing(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{})
	require.Equal(t, 0, s.Sweep(t.Context()))
}

func TestServingOneProxyTwiceIsRefused(t *testing.T) {
	s, _, _ := sweeping(t, servable(), true)

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	first := s.Serving()[0]

	_, err := s.Serve(t.Context(), pgwire())
	require.ErrorContains(t, err, "already served")

	require.Equal(t, []Socket{first}, s.Serving())
	require.True(t, listening(t, first.Port), "and the one that was there is untouched")
}
