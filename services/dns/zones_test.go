package dns

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	"github.com/taubyte/tau/services/worker/workertest"
)

// zones_test is about the zones projects declare: what an author wrote about the
// names they own, the names they point at resources, and nothing else.

// projectID and zoneID are the project a zone is declared in, and the zone.
const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	zoneID    = "ef9d2190-bc23-8f1f-b2bd-795167dbb307"
)

// declaredZone is a zone as an author writes it: at apex, with records, the labels it
// points at the project's proxy, and the function resolving the rest when one is
// named.
type declaredZone struct {
	apex, resolver string
	records        []string
	injected       []string
}

// zoneOf is a zone at apex with lines, and its resolver when one is named.
func zoneOf(apex, resolver string, lines ...string) declaredZone {
	return declaredZone{apex: apex, resolver: resolver, records: lines}
}

// pointing is z pointing labels at the project's proxy.
func (z declaredZone) pointing(labels ...string) declaredZone {
	z.injected = labels
	return z
}

// hosts is every name z's deployment is published with: the apex, and each name the
// zone points at a resource.
func (z declaredZone) hosts() []string {
	out := []string{z.apex}
	for _, label := range z.injected {
		out = append(out, label+"."+z.apex)
	}
	return out
}

// compiledWith is a project declaring zone z, compiled by tcc as a build compiles
// it, as manifests holds it.
func compiledWith(t testing.TB, z declaredZone) []byte {
	t.Helper()
	zone := "id: " + zoneID + "\nfqdn: " + z.apex + "\n"
	if len(z.records) > 0 {
		zone += "records:\n"
		for _, l := range z.records {
			zone += "    - " + strconv.Quote(l) + "\n"
		}
	}
	docs := map[string]string{"/zone/own.yaml": zone}
	if z.resolver != "" {
		docs["/zone/own.yaml"] += "resolver: " + z.resolver + "\n"
		docs["/package/resolver-code.yaml"] = "wasm: {}\n"
		docs["/function/"+z.resolver+".yaml"] = "package: resolver-code\nimplements: dns-resolver\nexecution:\n    call: resolve\n    timeout: 1s\n    memory: 8MB\n"
	}
	if len(z.injected) > 0 {
		docs["/zone/own.yaml"] += "inject:\n"
		for _, label := range z.injected {
			docs["/zone/own.yaml"] += "    - name: " + label + "\n      to:\n          proxy: pgwire\n"
		}
		docs["/package/image.yaml"] = "oci: {}\nsource:\n    image: ghcr.io/acme/postgres:16\n"
		docs["/service/db.yaml"] = "package: image\nports:\n    pg:\n        number: 5432\nexecution:\n    memory: 64MB\nscale:\n    min: 1\n    max: 1\n"
		docs["/proxy/pgwire.yaml"] = "forward:\n    service:\n        name: db\n        port: pg\n"
	}
	return compiledFrom(t, docs)
}

// compiledFrom is the project docs declare, each resource given an id of its own
// unless it carries one, compiled by tcc as a build compiles it.
func compiledFrom(t testing.TB, docs map[string]string) []byte {
	t.Helper()
	fs := fsys.NewMem()
	require.NoError(t, fs.WriteFile("/project.yaml", []byte("name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	for path, doc := range docs {
		if !strings.HasPrefix(doc, "id: ") {
			doc = "id: " + uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() + "\n" + doc
		}
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	b, err := specs.Encode(mapped)
	require.NoError(t, err)
	return b
}

// zoned is dns answering c on a node of its own, a project that declares z published
// to manifests elsewhere on the network, with a worker answering its resolver from r
// when there is one: dns reads the zone itself, through manifests.
func zoned(t *testing.T, c *cloud, z declaredZone, r *asked) server {
	t.Helper()
	return publishedZone(t, c, hostConfig{}, z.hosts(), compiledWith(t, z), r)
}

// publishedZone is dns answering c with its section cfg, compiled published for the
// project answering on hosts, and a worker answering from r when there is one.
func publishedZone(t testing.TB, c *cloud, cfg hostConfig, hosts []string, compiled []byte, r *asked) server {
	t.Helper()
	l := newLAN(t)
	manifeststest.Serve(t, l.instance(t)).Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	if r != nil {
		at := l.instance(t)
		workertest.Serve(t, at, r)
		l.resolvers, l.resolving = append(l.resolvers, r), append(l.resolving, at.ID())
	}
	s, _ := l.dns(t, c, cfg)
	return s
}

// unreadable is dns answering for a project that owns apex and whose compiled
// project cannot be read: manifests names its owner and holds nothing a project
// loads from.
func unreadable(t *testing.T, apex string, r *asked) server {
	t.Helper()
	return publishedZone(t, &cloud{}, hostConfig{}, []string{apex}, []byte("not a compiled project"), r)
}

func zoning(t *testing.T, apex string, lines ...string) server {
	t.Helper()
	return zoned(t, &cloud{}, zoneOf(apex, "", lines...), nil)
}

// TestATYPETHISSERVERCANNOTROUTE is the whole point: no amount of discovery
// produces an MX, and a project that moved its domain here and lost its mail
// has not moved its domain.
func TestAZoneAnswersTypesRoutingCannot(t *testing.T) {
	s := zoning(t, "example.com",
		"@ 3600 IN MX 10 mail.example.com.",
		`@ 3600 IN TXT "v=spf1 -all"`,
		"www 300 IN A 1.2.3.4",
		"docs 300 IN CNAME pages.example.net.",
	)

	mx := s.ask(t, query("example.com", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, mx.Rcode)
	require.Len(t, mx.Answer, 1)
	require.Equal(t, "mail.example.com.", mx.Answer[0].(*dns.MX).Mx)
	require.EqualValues(t, 10, mx.Answer[0].(*dns.MX).Preference)

	txt := s.ask(t, query("example.com", dns.TypeTXT))
	require.Len(t, txt.Answer, 1)
	require.Equal(t, []string{"v=spf1 -all"}, txt.Answer[0].(*dns.TXT).Txt)

	cname := s.ask(t, query("docs.example.com", dns.TypeCNAME))
	require.Len(t, cname.Answer, 1)
	require.Equal(t, "pages.example.net.", cname.Answer[0].(*dns.CNAME).Target)
}

// TestARELATIVENAMEISRELATIVETOTHEAPEX, which is what a zone file means and
// what an author writes.
func TestARelativeRecordResolvesUnderItsApex(t *testing.T) {
	s := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	reply := s.ask(t, query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String())
	require.Equal(t, "www.example.com.", reply.Answer[0].Header().Name)

	// And the apex itself is a different name.
	require.Empty(t, s.ask(t, query("example.com", dns.TypeA)).Answer)
}

// TestANAUTHOREDRECORDWINS over the resource the zone points the name at. It is the
// more specific statement: somebody wrote it down, about that exact name.
func TestAnAuthoredRecordBeatsTheResourceTheNameIsPointedAt(t *testing.T) {
	s := zoned(t, serving("shop.example.com", node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9"}}),
		zoneOf("example.com", "", "shop 300 IN A 1.2.3.4").pointing("shop"), nil)

	reply := s.ask(t, query("shop.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String(),
		"the authored record, not the node serving the name")
}

// A name the zone points at a proxy is answered by the proxies holding a socket for
// it, and one nothing serves now is unserved, not absent.
func TestANameTheZonePointsAtAProxyIsAnsweredByItsHolders(t *testing.T) {
	s := zoned(t, serving("shop.example.com", node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9", "2001:db8::9"}}),
		zoneOf("example.com", "").pointing("shop", "idle"), nil)

	reply := s.ask(t, query("Shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())
	aaaa := s.ask(t, query("shop.example.com", dns.TypeAAAA)).Answer
	require.Len(t, aaaa, 1)
	require.Equal(t, "2001:db8::9", aaaa[0].(*dns.AAAA).AAAA.String())

	mx := s.ask(t, query("shop.example.com", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, mx.Rcode, "the name exists and holds no MX")
	require.Empty(t, mx.Answer)

	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("idle.example.com", dns.TypeA)).Rcode)
}

// A name the zone points at a gateway is answered by the gateways, those holding its
// certificate first.
func TestANameTheZonePointsAtAGatewayIsAnsweredByTheGateways(t *testing.T) {
	gateways := serving(service.Gateway, node{Peer: "g1", Addresses: []string{"203.0.113.1"}})
	compiled := compiledFrom(t, map[string]string{
		"/zone/own.yaml":      "id: " + zoneID + "\nfqdn: example.com\ninject:\n    - name: www\n      to:\n          gateway: front\n",
		"/gateway/front.yaml": "routes:\n    - path: /\n      match: prefix\n      handler:\n          service:\n              name: web\n              port: http\n",
		"/package/image.yaml": "oci: {}\nsource:\n    image: ghcr.io/acme/web:1\n",
		"/service/web.yaml":   "package: image\nports:\n    http:\n        number: 80\nexecution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n",
	})
	s := publishedZone(t, gateways, hostConfig{}, []string{"example.com", "www.example.com"}, compiled, nil)

	reply := s.ask(t, query("www.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.1", reply.Answer[0].(*dns.A).A.String())
}

// A name with a name of the zone below it exists, so a resolver walking down to the
// one below is not told the whole branch is gone.
func TestANameAboveOneTheZoneHoldsIsNeverNXDOMAIN(t *testing.T) {
	s := zoned(t, &cloud{}, zoneOf("example.com", "", "a.b.c 300 IN TXT \"deep\"").pointing("db.eu"), nil)

	for _, name := range []string{"b.c.example.com", "c.example.com", "eu.example.com"} {
		reply := s.ask(t, query(name, dns.TypeA))
		require.Equal(t, dns.RcodeSuccess, reply.Rcode, name)
		require.Empty(t, reply.Answer, name)
	}
	require.Equal(t, dns.RcodeNameError, s.ask(t, query("x.b.c.example.com", dns.TypeA)).Rcode)
}

// TestANAMEWITHNORECORDOFTHATTYPEEXISTS. NOERROR with no records says "no A
// here"; SERVFAIL would say this server is broken and send the resolver away.
func TestANameDeclaredAtAnotherTypeIsNoerrorAndEmpty(t *testing.T) {
	s := zoning(t, "example.com", "@ 3600 IN MX 10 mail.example.com.")

	reply := s.ask(t, query("example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode, "the name exists and has no A")
	require.Empty(t, reply.Answer)
}

// A name its zone says nothing of does not exist: the zone is the whole statement.
func TestANameItsZoneSaysNothingOfIsNXDOMAIN(t *testing.T) {
	s := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	reply := s.ask(t, query("other.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeNameError, reply.Rcode)
	require.True(t, reply.Authoritative)
}

// A name in no zone this server answers for is not its to answer.
func TestANameInNoZoneIsRefused(t *testing.T) {
	s := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	for _, qtype := range []uint16{dns.TypeA, dns.TypeCAA, dns.TypeSRV} {
		reply := s.ask(t, query("shop.elsewhere.net", qtype))
		require.Equal(t, dns.RcodeRefused, reply.Rcode, dns.TypeToString[qtype])
		require.False(t, reply.Authoritative, "it is authoritative for nothing holding it")
		require.Empty(t, reply.Answer)
	}
}

// TestONETYPODOESNOTTAKEAZONEOFFTHEAIR. The author is the only party who can
// fix either, and one record missing is better than all of them.
func TestAnUnparseableLineIsSkippedAndTheRestAreServed(t *testing.T) {
	s := zoning(t, "example.com",
		"this is not a resource record at all",
		"www 300 IN A 1.2.3.4",
	)

	reply := s.ask(t, query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1, "the good line still answers")
}

// TestASOURCETHATFAILEDISNOTANANSWER: which zone the name is in could not be
// learnt, so it is neither served as if the zone were empty nor refused.
func TestAZoneThatCannotBeReadIsServfail(t *testing.T) {
	s := unreadable(t, "example.com", nil)

	require.Equal(t, dns.RcodeServerFailure, s.ask(t, query("www.example.com", dns.TypeA)).Rcode)
}
