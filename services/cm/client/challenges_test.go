package client_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/services/cm/client"
)

// clock is a time a test moves by hand.
type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// linked is two nodes' copies of the DNS-01 values of a cloud that issues
// certificates, and the network between the nodes.
type linked struct {
	a, b  *client.Challenges
	mn    *peer.Mocknet
	nodes [2]libp2ppeer.ID
}

// faults is how many faults the network has made between the two nodes. It only
// grows.
func (l linked) faults() uint64 { return l.mn.Faulted(l.nodes[0], l.nodes[1]) }

// settles reports whether cond holds within 5s. A write the network lost between
// the copies reaches the other only at its next resync, a minute on, so one that
// does not settle must be one the network faulted since since: the run is not
// counted, and runs again on copies of their own.
func (l linked) settles(t *testing.T, since uint64, cond func() bool, msg string) bool {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			require.NotEqual(t, since, l.faults(), msg)
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// copies are two copies on fresh nodes of mn, stamped by at. They are linked when
// they return: a write is published to the nodes its own knows to hold a copy, so
// one written before the other's subscription reached it waits for the next resync.
// pubsub does not open again a stream to a peer the network refused while the two
// stay connected, so a pair the network faulted before it linked is left, and
// another made.
func copies(t *testing.T, mn *peer.Mocknet, at *clock) linked {
	t.Helper()
	issuing := client.HostConfig{CM: client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}
	topic := pkgcache.Topic(client.Protocol)
	for {
		a := servicetest.New(t, mn)
		b := servicetest.New(t, mn, a)
		var out []*client.Challenges
		for _, n := range []*servicetest.Instance{a, b} {
			c, err := client.New(n).Challenges(t.Context(), issuing, at)
			require.NoError(t, err)
			t.Cleanup(func() { c.Close() })
			out = append(out, c)
		}
		l := linked{a: out[0], b: out[1], mn: mn, nodes: [2]libp2ppeer.ID{a.ID(), b.ID()}}
		heard := true
		for _, pair := range [][2]*servicetest.Instance{{a, b}, {b, a}} {
			deadline := time.Now().Add(10 * time.Second)
			for heard && !slices.Contains(pair[0].Messaging().ListPeers(topic), pair[1].ID()) {
				if time.Now().After(deadline) {
					require.NotZero(t, l.faults(), "%s never heard %s holds a copy", pair[0].ID(), pair[1].ID())
					heard = false
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if heard {
			return l
		}
	}
}

func TestAChallengeIsOnePerPresentationOnEveryCopy(t *testing.T) {
	at := &clock{at: time.Now()}
	mn := peertest.Net(t)
	ctx := t.Context()
	const name = "c.tau.example.io"
	holds := func(c *client.Challenges, want ...string) func() bool {
		return func() bool {
			values, err := c.Challenges(ctx, name)
			return err == nil && slices.Equal(values, want)
		}
	}
	presents := func(l linked) bool {
		a, b, since := l.a, l.b, l.faults()
		require.NoError(t, a.Present(ctx, name, "v"))
		require.NoError(t, b.Present(ctx, name, "v"))
		if !l.settles(t, since, holds(a, "v", "v"), "two orders presenting one value hold two entries") ||
			!l.settles(t, since, holds(b, "v", "v"), "a value presented on one copy never reached the other") {
			return false
		}
		require.NoError(t, b.CleanUp(ctx, name, "v"))
		require.NoError(t, b.CleanUp(ctx, name, "v"), "withdrawing twice is nothing")
		if !l.settles(t, since, holds(a, "v"), "b withdrew only its own") {
			return false
		}

		// EXPIRED, nothing answers, after the wait.
		at.advance(client.ChallengeTTL + time.Second)
		a.Wait(50 * time.Millisecond)
		_, err := a.Challenges(ctx, name)
		require.ErrorIs(t, err, client.ErrNoValue)

		// A VALUE ARRIVING DURING THE WAIT, from the other node, is answered.
		a.Wait(5 * time.Second)
		go func() {
			time.Sleep(200 * time.Millisecond)
			b.Present(context.Background(), "late.tau.example.io", "w")
		}()
		values, err := a.Challenges(ctx, "late.tau.example.io")
		if err != nil && l.faults() != since {
			return false
		}
		require.NoError(t, err)
		require.Equal(t, []string{"w"}, values)
		return true
	}
	for !presents(copies(t, mn, at)) {
	}
}

// An HTTP-01 answer is held open on every copy for its host and token only, until
// it is withdrawn or expires.
func TestAnHTTP01AnswerIsOpenOnEveryCopyForItsHostAndTokenOnly(t *testing.T) {
	at := &clock{at: time.Now()}
	mn := peertest.Net(t)
	ctx := t.Context()
	answers := func(c *client.Challenges, host, token, want string) func() bool {
		return func() bool {
			got, err := c.Answer(ctx, host, token)
			return err == nil && got == want
		}
	}
	opens := func(l linked) bool {
		a, b, since := l.a, l.b, l.faults()
		_, err := a.Answer(ctx, "www.example.com", "tok")
		require.ErrorIs(t, err, client.ErrNoAnswer)
		require.NoError(t, a.PresentHTTP(ctx, "WWW.Example.com.", "tok", "tok.thumb"))
		require.Eventually(t, answers(a, "www.example.com", "tok", "tok.thumb"), 5*time.Second, 10*time.Millisecond)
		if !l.settles(t, since, answers(b, "www.example.com", "tok", "tok.thumb"), "the other node's copy holds it") {
			return false
		}

		for _, other := range [][2]string{{"api.example.com", "tok"}, {"www.example.com", "TOK"}, {"www.example.com", "a/b"}, {"../www.example.com", "tok"}, {"", "tok"}} {
			_, err := b.Answer(ctx, other[0], other[1])
			require.ErrorIs(t, err, client.ErrNoAnswer, "%q on %q", other[1], other[0])
		}
		require.Error(t, a.PresentHTTP(ctx, "www.example.com", "a/b", "x"), "no token a CA makes is held")
		require.NoError(t, a.CleanUpHTTP(ctx, "www.example.com", "a/b"))

		require.NoError(t, a.CleanUpHTTP(ctx, "www.example.com", "tok"))
		if !l.settles(t, since, func() bool {
			_, err := b.Answer(ctx, "www.example.com", "tok")
			return errors.Is(err, client.ErrNoAnswer)
		}, "withdrawn on every copy") {
			return false
		}

		// ONE NEVER WITHDRAWN, its order dead with its node, expires.
		require.NoError(t, b.PresentHTTP(ctx, "www.example.com", "left", "left.thumb"))
		if !l.settles(t, since, answers(a, "www.example.com", "left", "left.thumb"), "a copy never held the other's answer") {
			return false
		}
		at.advance(client.ChallengeTTL + time.Second)
		_, err = a.Answer(ctx, "www.example.com", "left")
		require.ErrorIs(t, err, client.ErrNoAnswer)
		return true
	}
	for !opens(copies(t, mn, at)) {
	}
}

func TestACloudThatIssuesNothingHoldsNoChallenges(t *testing.T) {
	c, err := client.New(servicetest.New(t, peertest.Net(t))).Challenges(t.Context(), client.HostConfig{}, &clock{})
	require.NoError(t, err)
	require.Nil(t, c)
}
