package proxy

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweeping is a proxy sweeping on its own, placement having it carry carried.
func sweeping(t *testing.T, res *declared, carried ...Bind) (*Service, *cloud, *warnings) {
	t.Helper()
	c := newCloud(t, res, &workers{})
	c.placing(t)
	s, said := c.proxy(t, Config{CloudFqdn: "tau.example.io"})
	c.carry(s, carried...)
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

func TestASweepServesWhatPlacementSaysExactlyOnce(t *testing.T) {
	s, _, said := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond, "a sweep starts it")
	first := s.Serving()

	sweeps(t, s, 3)
	require.Equal(t, first, s.Serving(), "and the sweeps after it bind nothing again")
	require.Zero(t, said.len(), "nor find anything to say")
}

func TestAProxyNoLongerCarriedIsClosed(t *testing.T) {
	s, c, _ := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port
	require.True(t, listening(t, port))

	c.carry(s)
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "and it is published nowhere")
	require.False(t, listening(t, port), "the socket is gone")
}

func TestAProxyCarriedBetweenSweepsIsPickedUp(t *testing.T) {
	s, c, _ := sweeping(t, servable())

	sweeps(t, s, 2)
	require.Empty(t, s.Serving())

	c.carry(s, pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
}

func TestAnUnservableProxyIsReportedOnceAndRetriedForever(t *testing.T) {
	res := servable()
	res.tls = terminate
	s, _, said := sweeping(t, res, pgwire())

	require.Eventually(t, func() bool { return said.len() == 1 }, 5*time.Second, 5*time.Millisecond)
	sweeps(t, s, 5)
	require.Equal(t, 1, said.len(), "the same refusal about the same resource is said once")
	require.Empty(t, s.Serving())
}

func TestASweepWithNoPlacementDoesNothing(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{})
	require.Equal(t, 0, s.Sweep(t.Context()))
}

// What is served stays served while placement cannot be asked, rather than every
// socket closing, coming back on a new port, and moving its SRV record.
func TestAProxyKeepsWhatItServesWhilePlacementCannotBeAsked(t *testing.T) {
	s, c, said := sweeping(t, servable(), pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port

	c.placement.Fail(errors.New("placement is unreachable"))
	sweeps(t, s, 3)
	require.Len(t, s.Serving(), 1)
	require.True(t, listening(t, port), "on the socket it had")
	require.Zero(t, said.len(), "and refused nothing for it")

	c.placement.Fail(nil)
	c.carry(s)
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "until placement says it carries it no more")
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

// A proxy its deployment no longer declares is dropped, before placement stops
// assigning it, and is not refused for it.
func TestAProxyItsDeploymentDropsIsDropped(t *testing.T) {
	s, c, said := sweeping(t, servable(), pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port

	c.deploy(t, nil)
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "it kept a proxy its deployment dropped")
	require.False(t, listening(t, port))
	sweeps(t, s, 2)
	require.Zero(t, said.len(), "and refused nothing for it")
}

// A change to what a proxy's listener is bound with drains it, and it is served again
// while placement still assigns it here, on a socket that says the change. Any other
// change is taken on the socket it has.
func TestAProxyWhoseSocketChangedIsDrainedAndServedAgain(t *testing.T) {
	s, c, _ := sweeping(t, servable(), pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	first := s.Serving()[0]

	c.deploy(t, injected(servable(), "db"))
	require.Eventually(t, func() bool {
		got := s.Serving()
		return len(got) == 1 && got[0].Host != first.Host
	}, 5*time.Second, 5*time.Millisecond, "a proxy a zone now injects a name onto was not served under it")
	require.False(t, listening(t, first.Port), "the socket bound for the old name is closed")
}

// A name a zone adds to a proxy, behind the one it is bound with, is taken on the
// socket it has: what it reports is every name, and its listener stays.
func TestANameAddedBehindTheBoundOneIsTakenOnTheSocket(t *testing.T) {
	s, c, _ := sweeping(t, injected(servable(), "db"), pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	first := s.Serving()[0]

	c.deploy(t, injected(servable(), "db", "pg"))
	require.Eventually(t, func() bool {
		got := s.Serving()
		return len(got) == 1 && slices.Contains(got[0].Names, "pg.shop.example.com")
	}, 5*time.Second, 5*time.Millisecond, "the added name never reached the socket")
	require.Equal(t, first.Port, s.Serving()[0].Port, "on the listener it had")
	require.Equal(t, first.Host, s.Serving()[0].Host)
}

// A proxy sweeps when placement or manifests tells it what it read changed, not on
// its interval: here an hour, which nothing waits for.
func TestAProxySweepsWhenItIsTold(t *testing.T) {
	c := newCloud(t, servable(), &workers{})
	c.placing(t)
	s, _ := c.proxy(t, Config{CloudFqdn: "tau.example.io", Sweep: time.Hour})

	c.carry(s, pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 10*time.Second, 5*time.Millisecond,
		"placement's word did not start it")

	c.deploy(t, nil)
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 10*time.Second, 5*time.Millisecond,
		"manifests' word did not drop it")
}
