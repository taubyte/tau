package dns

import (
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
)

func TestTheCloudsZoneAnswersCAAAtEveryName(t *testing.T) {
	l := newLAN(t)
	published(t, l)
	s, _ := l.dns(t, &cloud{}, hostConfig{
		Config:    Config{CAA: []CAA{{Zone: "G.Example.com.", Issuer: "letsencrypt.org"}}},
		CloudFqdn: "g.example.com",
	})
	for _, name := range []string{"g.example.com", "p.g.example.com", "a.p.g.example.com"} {
		reply := s.Answer(query(name, dns.TypeCAA))
		require.Equal(t, dns.RcodeSuccess, reply.Rcode, name)
		require.Len(t, reply.Answer, 1, name)
		caa := reply.Answer[0].(*dns.CAA)
		require.Equal(t, "issue", caa.Tag)
		require.Equal(t, "letsencrypt.org", caa.Value)
	}

	// Outside the zone it is not this server's to answer.
	require.Equal(t, dns.RcodeRefused, s.Answer(query("xg.example.com", dns.TypeCAA)).Rcode)
}

// A zone a project declares inside one the operator issues for keeps the operator's
// CAA unless its author wrote their own.
func TestAProjectsZoneTakesTheOperatorsCAAUnlessItWritesItsOwn(t *testing.T) {
	operator := hostConfig{Config: Config{CAA: []CAA{{Zone: "example.com", Issuer: "letsencrypt.org"}}}}
	z := zoneOf("example.com", "", `@ 300 IN CAA 0 issue "pki.example.net"`).pointing("shop")
	s := publishedZone(t, &cloud{}, operator, z.hosts(), compiledWith(t, z), nil)

	reply := s.Answer(query("shop.example.com", dns.TypeCAA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "letsencrypt.org", reply.Answer[0].(*dns.CAA).Value, "nothing written at the name: the operator's")

	reply = s.Answer(query("example.com", dns.TypeCAA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "pki.example.net", reply.Answer[0].(*dns.CAA).Value, "the author's own")
}
