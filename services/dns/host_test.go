package dns

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/certificate"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	"github.com/taubyte/tau/services/cm"
)

// cloudWide is what a node decodes into every section before the section's own.
type cloudWide struct {
	CM cm.Config `yaml:"cm,omitempty"`
}

func roundTrip(from, into any) error {
	raw, err := yaml.Marshal(from)
	if err != nil {
		return err
	}
	return yaml.Unmarshal(raw, into)
}

// names is a node's catalog: each service by name, with its protocol.
type names map[string]protocol.ID

func (n names) ServiceProtocols() map[string]protocol.ID { return n }

// databases is the node's shared databases over one store per name, one that cannot
// open any, or one whose stores fail every read once down is set.
type databases struct {
	f    *kvdbmock.Factory
	err  error
	down *atomic.Bool
}

func (d databases) Database(name string, _ kvdb.Retention) (kvdb.Instance, error) {
	if d.err != nil {
		return nil, d.err
	}
	db, err := d.f.New(nil, name, 0)
	if err != nil || d.down == nil {
		return db, err
	}
	return failing{Instance: db, down: d.down}, nil
}

// issuing is a cloud that issues certificates.
var issuing = cm.Config{Certificate: cm.CertificateConfig{ACME: certificate.ACME{Enabled: true}}}

func TestDnsStartsFromItsNodeAndAnswersThere(t *testing.T) {
	l := newLAN(t)
	l.cm = issuing
	builder := l.serving(t, catalog["build"])
	s, in := l.dns(t, &cloud{}, hostConfig{CloudFqdn: "tau.example.io"}, catalog, databases{f: kvdbmock.New()})

	// A DNS-01 VALUE PRESENTED IN THE NODE'S COPY OF THE CHALLENGE STORE, as a cm
	// client on the node presents one, is what dns answers.
	presenting, err := cm.ChallengesOn(t.Context(), servicetest.As(in, Name))
	require.NoError(t, err)
	t.Cleanup(func() { presenting.Close() })
	require.NoError(t, presenting.Present(t.Context(), "build.tau.servicetest", "proof"))

	addrs := s.Addrs()
	require.Len(t, addrs, 2, "udp and tcp, on the section's address")
	var udp string
	for _, a := range addrs {
		if a.Network() == "udp" {
			udp = a.String()
		}
	}
	ask := func(name string, qtype uint16) *dns.Msg {
		reply, _, err := (&dns.Client{Timeout: 3 * time.Second}).ExchangeContext(t.Context(), query(name, qtype), udp)
		require.NoError(t, err)
		return reply
	}

	// A SERVICE THE CATALOG NAMES, under tau.<cloud>, answered with the nodes discovery
	// finds serving its protocol, at the address each announces.
	reply := ask("build.tau.servicetest", dns.TypeAAAA)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, peer.ClientAddressesOf(in.Host(), builder.ID())[0], reply.Answer[0].(*dns.AAAA).AAAA.String())

	reply = ask("_acme-challenge.build.tau.servicetest", dns.TypeTXT)
	require.Len(t, reply.Answer, 1, "DNS-01 from the node's copy of the challenge store")
	require.Equal(t, []string{"proof"}, reply.Answer[0].(*dns.TXT).Txt)

	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "close is idempotent")
}

func TestACloudIssuingNothingAnswersNoChallenge(t *testing.T) {
	s, _ := newLAN(t).dns(t, &cloud{}, hostConfig{CloudFqdn: "tau.example.io"}, catalog)
	require.Nil(t, s.from.challenges)
	require.NotNil(t, s.from.services)
	require.NotNil(t, s.from.generated)
}

// A node that knows no generated zone answers no generated name, and still names
// the cloud's services under tau.<cloud>, which the zone has no part in (D108).
func TestANodeWithNoZoneAnswersNoGeneratedName(t *testing.T) {
	s, _ := newLAN(t).dns(t, &cloud{}, hostConfig{}, names{"build": "/test/build/v1"})
	require.Nil(t, s.from.generated)
	require.Equal(t, &Services{Zone: "tau.servicetest", Protocols: map[string]protocol.ID{"build": "/test/build/v1"}}, s.from.services)
	require.NotNil(t, s.from.zones, "a zone is read through manifests, with nothing beside dns")
}

// starting is dns started on an instance of its own on l, configured by section, or
// why it would not start.
func starting(t *testing.T, l *lan, section func(any) error, beside ...any) error {
	t.Helper()
	in := l.instance(t)
	in.Configure(Name, section)
	for _, b := range beside {
		in.Carry(b)
	}
	s, err := New(in.For(t, Name))
	if err != nil {
		return err
	}
	t.Cleanup(func() { s.Close() })
	return s.Start(t.Context())
}

func TestDnsRefusesWhatItCannotStartWith(t *testing.T) {
	l := newLAN(t)
	listen := hostConfig{Config: Config{Listen: "127.0.0.1:0"}}
	require.NoError(t, starting(t, l, l.section(listen)), "dns starts with nothing beside it")

	require.ErrorContains(t, starting(t, l, func(any) error { return errors.New("no such key") }), "no such key")

	l.cm = issuing
	require.ErrorContains(t, starting(t, l, l.section(listen), databases{err: errors.New("challenge store gone")}), "challenge store gone")
	l.cm = cm.Config{}

	bad := listen
	bad.MaxRecords = -1
	require.Error(t, starting(t, l, l.section(bad)), "a section that does not validate")

	for _, caa := range []CAA{{Zone: "g.example.com"}, {Issuer: "letsencrypt.org"}} {
		bad := listen
		bad.CAA = []CAA{caa}
		require.ErrorContains(t, starting(t, l, l.section(bad)), "caa record")
	}
}
