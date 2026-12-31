package proxy

import (
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// sweeping is a proxy sweeping on its own, placement having it carry carried.
func sweeping(t *testing.T, res *declared, carried ...Bind) (*proxied, *cloud, *warnings) {
	t.Helper()
	return sweepingEvery(t, 0, res, carried...)
}

// sweepingEvery is sweeping on an interval of every, or the tests' own for zero.
func sweepingEvery(t *testing.T, every time.Duration, res *declared, carried ...Bind) (*proxied, *cloud, *warnings) {
	t.Helper()
	c := newCloud(t, res, &workers{})
	c.placing(t)
	s, said := c.proxy(t, Config{CloudFqdn: "tau.example.io", Sweep: every})
	c.carry(s, carried...)
	return s, c, said
}

// sweeps is n more sweeps, each starting nothing.
func sweeps(t *testing.T, s *proxied, n int) {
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
	// A sweep the network failed says why, and its next serves it.
	if s.faults() == 0 {
		require.Zero(t, said.len(), "a sweep starting it found something to say")
	}
	before := said.len()

	sweeps(t, s, 3)
	require.Equal(t, first, s.Serving(), "and the sweeps after it bind nothing again")
	require.Equal(t, before, said.len(), "nor find anything to say")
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

// The test sweeps by itself, the proxy's own loop sweeping only when told: a fault
// read beside the sweeps counted is a reason of its own, said anew.
func TestAnUnservableProxyIsReportedOnceAndRetriedForever(t *testing.T) {
	s, _, said := sweepingEvery(t, time.Hour, unservable(), pgwire())

	require.Eventually(t, func() bool {
		s.Sweep(t.Context())
		return strings.Contains(said.all(), ErrUnservable.Error())
	}, 5*time.Second, 5*time.Millisecond)
	s.trials(t, func(r trial) {
		before := said.len()
		sweeps(t, s, 5)
		if r.faulted() {
			return
		}
		require.Equal(t, before, said.len(), "the same refusal about the same resource is said once")
	})
	require.Empty(t, s.Serving())
}

func TestASweepWithNoPlacementDoesNothing(t *testing.T) {
	s, _ := served(t, Config{CloudFqdn: "tau.example.io"}, servable(), &workers{})
	require.Equal(t, 0, s.Sweep(t.Context()))
}

// What is served stays served while placement cannot be asked, rather than every
// socket closing, coming back on a new port, and moving its SRV record. A connection
// to it meanwhile is not carried, since no worker can be named for it.
func TestAProxyKeepsWhatItServesWhilePlacementCannotBeAsked(t *testing.T) {
	s, c, said := sweeping(t, servable(), pgwire())
	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port
	before := said.len()

	unreachable := errors.New("placement is unreachable")
	c.placement.Fail(unreachable)
	sweeps(t, s, 3)
	require.Len(t, s.Serving(), 1)
	require.Equal(t, before, said.len(), "and refused nothing for it")
	// The probe's own connection says why it was not carried, on a run the network
	// carried intact: a faulted one may fail it at another step first.
	s.trials(t, func(r trial) {
		from := said.len()
		require.True(t, listening(t, port), "on the socket it had")
		r.until(t, func() bool { return said.toldSince(from, unreachable.Error()) }, 10*time.Second, "a connection meanwhile is not carried, and says why")
	})

	c.placement.Fail(nil)
	c.carry(s)
	require.Eventually(t, func() bool { return len(s.Serving()) == 0 }, 5*time.Second, 5*time.Millisecond, "until placement says it carries it no more")
}

func TestServingOneProxyTwiceIsRefused(t *testing.T) {
	s, _, _ := sweeping(t, servable(), pgwire())

	require.Eventually(t, func() bool { return len(s.Serving()) == 1 }, 5*time.Second, 5*time.Millisecond)
	first := s.Serving()[0]

	_, err := serving(t, s, pgwire())
	require.ErrorContains(t, err, "already served")

	require.Equal(t, []Socket{first}, s.Serving())
	require.True(t, listening(t, first.Port), "and the one that was there is untouched")
}

// A proxy its deployment no longer declares is dropped, before placement stops
// assigning it, and is not refused for it. The test is the only one sweeping: the
// proxy's own loop, sweeping when told, would serve beside it and say the proxy is
// already served. A read the network failed is said, as a reason of its own.
func TestAProxyItsDeploymentDropsIsDropped(t *testing.T) {
	s, c, said := sweepingEvery(t, time.Hour, servable(), pgwire())
	s.stop()
	<-s.done
	require.Eventually(t, func() bool {
		s.Sweep(t.Context())
		return len(s.Serving()) == 1
	}, 5*time.Second, 5*time.Millisecond)
	port := s.Serving()[0].Port
	// A sweep made before the proxy's services were found can have said why it
	// served nothing yet.
	served := said.len()

	c.deploy(t, nil)
	require.Eventually(t, func() bool {
		s.Sweep(t.Context())
		return len(s.Serving()) == 0
	}, 5*time.Second, 5*time.Millisecond, "it kept a proxy its deployment dropped")
	require.False(t, listening(t, port))
	s.trials(t, func(r trial) {
		before := said.len()
		sweeps(t, s, 2)
		if r.faulted() {
			return
		}
		require.Equal(t, before, said.len(), "and refused nothing for it")
	})
	if s.faults() == 0 {
		require.Equal(t, served, said.len(), "nor was anything said while it was dropped:\n%s", said.all())
	}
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
