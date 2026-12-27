package client_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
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

// copies are two nodes' copies of the DNS-01 values of a cloud that issues
// certificates, each on its own node, stamped by at. They are linked when they
// return: a write is published to the nodes its own knows to hold a copy, so one
// written before the other's subscription reached it waits for the next resync.
func copies(t *testing.T, at *clock) (*client.Challenges, *client.Challenges) {
	t.Helper()
	mn := peertest.Net(t)
	a := servicetest.New(t, mn)
	b := servicetest.New(t, mn, a)
	issuing := client.HostConfig{CM: client.Config{Certificate: client.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}
	var out []*client.Challenges
	for _, n := range []*servicetest.Instance{a, b} {
		c, err := client.New(n).Challenges(t.Context(), issuing, at)
		require.NoError(t, err)
		t.Cleanup(func() { c.Close() })
		out = append(out, c)
	}
	topic := pkgcache.Topic(client.Protocol)
	for _, pair := range [][2]*servicetest.Instance{{a, b}, {b, a}} {
		require.Eventually(t, func() bool {
			return slices.Contains(pair[0].Messaging().ListPeers(topic), pair[1].ID())
		}, 10*time.Second, 10*time.Millisecond, "%s never heard %s holds a copy", pair[0].ID(), pair[1].ID())
	}
	return out[0], out[1]
}

func TestAChallengeIsOnePerPresentationOnEveryCopy(t *testing.T) {
	at := &clock{at: time.Now()}
	a, b := copies(t, at)
	ctx := t.Context()
	const name = "c.tau.example.io"
	holds := func(c *client.Challenges, want ...string) func() bool {
		return func() bool {
			values, err := c.Challenges(ctx, name)
			return err == nil && slices.Equal(values, want)
		}
	}

	require.NoError(t, a.Present(ctx, name, "v"))
	require.NoError(t, b.Present(ctx, name, "v"))
	require.Eventually(t, holds(a, "v", "v"), 5*time.Second, 10*time.Millisecond, "two orders presenting one value hold two entries")
	require.Eventually(t, holds(b, "v", "v"), 5*time.Second, 10*time.Millisecond)
	require.NoError(t, b.CleanUp(ctx, name, "v"))
	require.NoError(t, b.CleanUp(ctx, name, "v"), "withdrawing twice is nothing")
	require.Eventually(t, holds(a, "v"), 5*time.Second, 10*time.Millisecond, "b withdrew only its own")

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
	require.NoError(t, err)
	require.Equal(t, []string{"w"}, values)
}

// An HTTP-01 answer is held open on every copy for its host and token only, until
// it is withdrawn or expires.
func TestAnHTTP01AnswerIsOpenOnEveryCopyForItsHostAndTokenOnly(t *testing.T) {
	at := &clock{at: time.Now()}
	a, b := copies(t, at)
	ctx := t.Context()
	answers := func(c *client.Challenges, host, token, want string) func() bool {
		return func() bool {
			got, err := c.Answer(ctx, host, token)
			return err == nil && got == want
		}
	}

	_, err := a.Answer(ctx, "www.example.com", "tok")
	require.ErrorIs(t, err, client.ErrNoAnswer)
	require.NoError(t, a.PresentHTTP(ctx, "WWW.Example.com.", "tok", "tok.thumb"))
	require.Eventually(t, answers(a, "www.example.com", "tok", "tok.thumb"), 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, answers(b, "www.example.com", "tok", "tok.thumb"), 5*time.Second, 10*time.Millisecond, "the other node's copy holds it")

	for _, other := range [][2]string{{"api.example.com", "tok"}, {"www.example.com", "TOK"}, {"www.example.com", "a/b"}, {"../www.example.com", "tok"}, {"", "tok"}} {
		_, err := b.Answer(ctx, other[0], other[1])
		require.ErrorIs(t, err, client.ErrNoAnswer, "%q on %q", other[1], other[0])
	}
	require.Error(t, a.PresentHTTP(ctx, "www.example.com", "a/b", "x"), "no token a CA makes is held")
	require.NoError(t, a.CleanUpHTTP(ctx, "www.example.com", "a/b"))

	require.NoError(t, a.CleanUpHTTP(ctx, "www.example.com", "tok"))
	require.Eventually(t, func() bool {
		_, err := b.Answer(ctx, "www.example.com", "tok")
		return errors.Is(err, client.ErrNoAnswer)
	}, 5*time.Second, 10*time.Millisecond, "withdrawn on every copy")

	// ONE NEVER WITHDRAWN, its order dead with its node, expires.
	require.NoError(t, b.PresentHTTP(ctx, "www.example.com", "left", "left.thumb"))
	require.Eventually(t, answers(a, "www.example.com", "left", "left.thumb"), 5*time.Second, 10*time.Millisecond)
	at.advance(client.ChallengeTTL + time.Second)
	_, err = a.Answer(ctx, "www.example.com", "left")
	require.ErrorIs(t, err, client.ErrNoAnswer)
}

func TestACloudThatIssuesNothingHoldsNoChallenges(t *testing.T) {
	c, err := client.New(servicetest.New(t, peertest.Net(t))).Challenges(t.Context(), client.HostConfig{}, &clock{})
	require.NoError(t, err)
	require.Nil(t, c)
}
