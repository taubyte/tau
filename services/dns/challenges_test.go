package dns

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	cm "github.com/taubyte/tau/services/cm/client"
)

// presenting is dns in a cloud issuing certificates for tau.example.io, and cm's
// writer of DNS-01 values on its node: each holding its own copy of the values.
func presenting(t *testing.T) (server, *cm.Challenges) {
	t.Helper()
	l := newLAN(t)
	l.cm = issuing
	s, in := l.dns(t, &cloud{}, hostConfig{CloudFqdn: "tau.example.io."}, catalog)
	h := servicetest.As(in, Name)
	var at cm.HostConfig
	require.NoError(t, h.Config(&at))
	writer, err := cm.New(in).Challenges(t.Context(), at, h)
	require.NoError(t, err)
	t.Cleanup(func() { writer.Close() })
	return s, writer
}

func TestADNS01ChallengeIsAnsweredFromTheCertificateNodes(t *testing.T) {
	s, writer := presenting(t)
	for fqdn, values := range map[string][]string{
		"build.tau.example.io": {"one", "two"},
		"tau.example.io":       {"apex"},
		"auth.tau.servicetest": {"service"},
	} {
		for _, v := range values {
			require.NoError(t, writer.Present(t.Context(), fqdn, v))
		}
	}

	// The reader answers once any value has reached its copy; wait for both.
	var reply *dns.Msg
	require.Eventually(t, func() bool {
		reply = s.ask(t, query("_acme-challenge.Build.tau.example.io", dns.TypeTXT))
		return len(reply.Answer) == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	var txt []string
	for _, rr := range reply.Answer {
		txt = append(txt, rr.(*dns.TXT).Txt...)
	}
	require.ElementsMatch(t, []string{"one", "two"}, txt)

	// The zone's own, which is where a wildcard is proved.
	reply = s.ask(t, query("_acme-challenge.tau.example.io", dns.TypeTXT))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, []string{"apex"}, reply.Answer[0].(*dns.TXT).Txt)

	// A name under tau.<cloud>, where the cloud's own services are named.
	reply = s.ask(t, query("_acme-challenge.auth.tau.servicetest", dns.TypeTXT))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, []string{"service"}, reply.Answer[0].(*dns.TXT).Txt)

	// Nothing presented is SERVFAIL, not "no record": the value may not have
	// reached this node yet. Another type holds nothing.
	reply = s.ask(t, query("_acme-challenge.other.tau.example.io", dns.TypeTXT))
	require.Equal(t, dns.RcodeServerFailure, reply.Rcode)
	require.Empty(t, reply.Answer)
	reply = s.ask(t, query("_acme-challenge.build.tau.example.io", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)

	// Outside the zone it is not this function's name.
	reply = s.ask(t, query("_acme-challenge.example.com", dns.TypeTXT))
	require.Empty(t, reply.Answer)
}

// unanswering is a copy of the challenges that cannot be read.
type unanswering struct{}

var errDown = errors.New("the challenge store is down")

func (unanswering) Challenges(context.Context, string) ([]string, error) { return nil, errDown }

// A reader that cannot answer is SERVFAIL, never "no record".
func TestAChallengeStoreThatCannotBeReadIsSERVFAIL(t *testing.T) {
	s, writer := presenting(t)
	require.NoError(t, writer.Present(t.Context(), "tau.example.io", "apex"))
	s.from.challenges = challengesOver(unanswering{}, "tau.example.io")
	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("_acme-challenge.tau.example.io", dns.TypeTXT)).Rcode)
}

func TestChallengesNeedAZone(t *testing.T) {
	require.Nil(t, challengesOver(nil, "", "."))
	require.Equal(t, []string{"tau.example.io"}, challengesOver(nil, "Tau.Example.io.").zones)
}
