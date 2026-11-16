package dns

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service/servicetest"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	"github.com/taubyte/tau/services/cm"
)

// presenting is dns in a cloud issuing certificates for tau.example.io, and cm's
// writer of DNS-01 values on its node: both over the node's databases.
func presenting(t *testing.T, dbs databases) (*Service, *cm.Challenges) {
	t.Helper()
	l := newLAN(t)
	l.cm = issuing
	s, in := l.dns(t, &cloud{}, hostConfig{CloudFqdn: "tau.example.io."}, catalog, dbs)
	writer, err := cm.ChallengesOn(t.Context(), servicetest.As(in, Name))
	require.NoError(t, err)
	t.Cleanup(func() { writer.Close() })
	return s, writer
}

func TestADNS01ChallengeIsAnsweredFromTheCertificateNodes(t *testing.T) {
	s, writer := presenting(t, databases{f: kvdbmock.New()})
	for fqdn, values := range map[string][]string{
		"build.tau.example.io": {"one", "two"},
		"tau.example.io":       {"apex"},
		"auth.tau.servicetest": {"service"},
	} {
		for _, v := range values {
			require.NoError(t, writer.Present(t.Context(), fqdn, v))
		}
	}

	reply := s.Answer(query("_acme-challenge.Build.tau.example.io", dns.TypeTXT))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 2)
	var txt []string
	for _, rr := range reply.Answer {
		txt = append(txt, rr.(*dns.TXT).Txt...)
	}
	require.ElementsMatch(t, []string{"one", "two"}, txt)

	// The zone's own, which is where a wildcard is proved.
	reply = s.Answer(query("_acme-challenge.tau.example.io", dns.TypeTXT))
	require.Equal(t, []string{"apex"}, reply.Answer[0].(*dns.TXT).Txt)

	// A name under tau.<cloud>, where the cloud's own services are named (D108).
	reply = s.Answer(query("_acme-challenge.auth.tau.servicetest", dns.TypeTXT))
	require.Equal(t, []string{"service"}, reply.Answer[0].(*dns.TXT).Txt)

	// Nothing presented is SERVFAIL, not "no record": the value may not have
	// reached this node yet. Another type holds nothing.
	reply = s.Answer(query("_acme-challenge.other.tau.example.io", dns.TypeTXT))
	require.Equal(t, dns.RcodeServerFailure, reply.Rcode)
	require.Empty(t, reply.Answer)
	reply = s.Answer(query("_acme-challenge.build.tau.example.io", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Empty(t, reply.Answer)

	// Outside the zone it is not this function's name.
	reply = s.Answer(query("_acme-challenge.example.com", dns.TypeTXT))
	require.Empty(t, reply.Answer)
}

// failing is the node's challenge store once it can no longer be read.
type failing struct {
	kvdb.Instance
	down *atomic.Bool
}

var errDown = errors.New("the challenge store is down")

func (f failing) Get(ctx context.Context, key string) ([]byte, error) {
	if f.down.Load() {
		return nil, errDown
	}
	return f.Instance.Get(ctx, key)
}

func (f failing) List(ctx context.Context, prefix string) ([]string, error) {
	if f.down.Load() {
		return nil, errDown
	}
	return f.Instance.List(ctx, prefix)
}

// A reader that cannot answer is SERVFAIL, never "no record".
func TestAChallengeStoreThatCannotBeReadIsSERVFAIL(t *testing.T) {
	down := &atomic.Bool{}
	s, writer := presenting(t, databases{f: kvdbmock.New(), down: down})
	require.NoError(t, writer.Present(t.Context(), "tau.example.io", "apex"))
	down.Store(true)
	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("_acme-challenge.tau.example.io", dns.TypeTXT)).Rcode)
}

func TestChallengesNeedAZone(t *testing.T) {
	require.Nil(t, challengesOver(nil, "", "."))
	require.Equal(t, []string{"tau.example.io"}, challengesOver(nil, "Tau.Example.io.").zones)
}
