package proxy

import (
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweeping is a proxy beside a worker holding held, sweeping on its own.
func sweeping(t *testing.T, res map[string]any, held ...Bind) (*Service, *deployments, *warnings) {
	t.Helper()
	d := &deployments{}
	d.set(held...)
	s, said := newCloud(t, res, &workers{}).proxy(t, Config{CloudFqdn: "tau.example.io"}, d)
	return s, d, said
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
	s, d, said := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond, "a sweep starts it")
	first := s.Serving()

	d.after(t, 3)
	require.Equal(t, first, s.Serving(), "and the sweeps after it bind nothing again")
	require.Zero(t, said.len(), "nor find anything to say")
}

func TestAProxyNoLongerHeldIsClosed(t *testing.T) {
	s, d, _ := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port
	require.True(t, listening(t, port))

	d.set()
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "and it is published nowhere")
	require.False(t, listening(t, port), "the socket is gone")
}

func TestAProxyDeployedBetweenSweepsIsPickedUp(t *testing.T) {
	s, d, _ := sweeping(t, servable())

	d.after(t, 2)
	require.Empty(t, s.Serving())

	d.set(pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
}

func TestAnUnservableProxyIsReportedOnceAndRetriedForever(t *testing.T) {
	res := servable()
	res["tls"] = map[string]any{"mode": "terminate"}
	s, d, said := sweeping(t, res, pgwire())

	d.after(t, 5)
	require.Equal(t, 1, said.len(), "the same refusal about the same resource is said once")
	require.Empty(t, s.Serving())
}

func TestASweepWithNoDeploymentsDoesNothing(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{})
	require.Equal(t, 0, s.Sweep(t.Context()))
}

func TestServingOneProxyTwiceIsRefused(t *testing.T) {
	s, _, _ := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	first := s.Serving()[0]

	_, err := s.Serve(t.Context(), pgwire())
	require.ErrorContains(t, err, "already served")

	require.Equal(t, []Socket{first}, s.Serving())
	require.True(t, listening(t, first.Port), "and the one that was there is untouched")
}
