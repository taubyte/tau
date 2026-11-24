package dns

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/miekg/dns"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	"github.com/taubyte/tau/services/worker/workertest"
)

// zones_test is about the half of this server that is not routing: a static
// assertion an author wrote, in zone-file notation, about names they own.

// projectID and zoneID are the project a zone is declared in, and the zone.
const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	zoneID    = "ef9d2190-bc23-8f1f-b2bd-795167dbb307"
)

// declaredZone is a zone as an author writes it: at apex, with records, and the
// function resolving the rest when one is named.
type declaredZone struct {
	apex, resolver string
	records        []string
}

// zoneOf is a zone at apex with lines, and its resolver when one is named.
func zoneOf(apex, resolver string, lines ...string) declaredZone {
	return declaredZone{apex: apex, resolver: resolver, records: lines}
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
	docs := map[string]string{
		"/project.yaml":  "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/zone/own.yaml": zone,
	}
	if z.resolver != "" {
		docs["/zone/own.yaml"] += "resolver:\n    name: " + z.resolver + "\n"
		docs["/package/resolver-code.yaml"] = "type: wasm\n"
		docs["/function/"+z.resolver+".yaml"] = "package:\n    name: resolver-code\nimplements: dns-resolver\nexecution:\n    call: resolve\n    timeout: 1s\n    memory: 8MB\n"
	}

	fs := afero.NewMemMapFs()
	for path, doc := range docs {
		if path != "/project.yaml" && !strings.HasPrefix(doc, "id: ") {
			doc = "id: " + uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() + "\n" + doc
		}
		require.NoError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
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
func zoned(t *testing.T, c *cloud, z declaredZone, r *asked) *Service {
	t.Helper()
	return publishedZone(t, c, z.apex, compiledWith(t, z), r)
}

// publishedZone is dns answering c, compiled published for the project that owns
// apex, and a worker answering from r when there is one.
func publishedZone(t *testing.T, c *cloud, apex string, compiled []byte, r *asked) *Service {
	t.Helper()
	l := newLAN(t)
	manifeststest.Serve(t, l.instance(t)).Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled, Hosts: []string{apex},
	})
	if r != nil {
		workertest.Serve(t, l.instance(t), r)
	}
	s, _ := l.dns(t, c, hostConfig{})
	return s
}

// unreadable is dns answering for a project that owns apex and whose compiled
// project cannot be read: manifests names its owner and holds nothing a project
// loads from.
func unreadable(t *testing.T, apex string, r *asked) *Service {
	t.Helper()
	return publishedZone(t, &cloud{}, apex, []byte("not a compiled project"), r)
}

func zoning(t *testing.T, apex string, lines ...string) *Service {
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

	mx := s.Answer(query("example.com", dns.TypeMX))
	require.Equal(t, dns.RcodeSuccess, mx.Rcode)
	require.Len(t, mx.Answer, 1)
	require.Equal(t, "mail.example.com.", mx.Answer[0].(*dns.MX).Mx)
	require.EqualValues(t, 10, mx.Answer[0].(*dns.MX).Preference)

	txt := s.Answer(query("example.com", dns.TypeTXT))
	require.Len(t, txt.Answer, 1)
	require.Equal(t, []string{"v=spf1 -all"}, txt.Answer[0].(*dns.TXT).Txt)

	cname := s.Answer(query("docs.example.com", dns.TypeCNAME))
	require.Len(t, cname.Answer, 1)
	require.Equal(t, "pages.example.net.", cname.Answer[0].(*dns.CNAME).Target)
}

// TestARELATIVENAMEISRELATIVETOTHEAPEX, which is what a zone file means and
// what an author writes.
func TestARelativeRecordResolvesUnderItsApex(t *testing.T) {
	s := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	reply := s.Answer(query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String())
	require.Equal(t, "www.example.com.", reply.Answer[0].Header().Name)

	// And the apex itself is a different name.
	require.Empty(t, s.Answer(query("example.com", dns.TypeA)).Answer)
}

// TestANAUTHOREDRECORDWINS over anything that could be routed. It is the more
// specific statement: somebody wrote it down, about that exact name.
func TestAnAuthoredRecordBeatsARoutedOne(t *testing.T) {
	s := zoned(t, serving("shop.example.com", node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9"}}),
		zoneOf("example.com", "", "shop 300 IN A 1.2.3.4"), nil)

	reply := s.Answer(query("shop.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String(),
		"the authored record, not the node serving the name")
}

// TestANAMEWITHNORECORDOFTHATTYPEEXISTS. NOERROR with no records says "no A
// here"; SERVFAIL would say this server is broken and send the resolver away.
func TestANameDeclaredAtAnotherTypeIsNoerrorAndEmpty(t *testing.T) {
	s := zoning(t, "example.com", "@ 3600 IN MX 10 mail.example.com.")

	reply := s.Answer(query("example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode, "the name exists and has no A")
	require.Empty(t, reply.Answer)
}

// TestANAMENOZONEDECLARESISSTILLSERVFAIL, because nothing is serving it.
func TestANameNoZoneDeclaresFallsThrough(t *testing.T) {
	s := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("other.example.com", dns.TypeA)).Rcode)
}

// TestONETYPODOESNOTTAKEAZONEOFFTHEAIR. The author is the only party who can
// fix either, and one record missing is better than all of them.
func TestAnUnparseableLineIsSkippedAndTheRestAreServed(t *testing.T) {
	s := zoning(t, "example.com",
		"this is not a resource record at all",
		"www 300 IN A 1.2.3.4",
	)

	reply := s.Answer(query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1, "the good line still answers")
}

// TestASOURCETHATFAILEDISNOTANANSWER, and the query falls through to routing
// rather than being served as if the zone were empty.
func TestAZoneSourceThatErrorsFallsThrough(t *testing.T) {
	s := unreadable(t, "example.com", nil)

	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("www.example.com", dns.TypeA)).Rcode)
}

// TestNOZONESOURCEATALL answers exactly what it could before, which is what
// makes this additive.
func TestAServerWithNoZoneSourceStillRoutes(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9"}}), nil)

	reply := s.Answer(query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())
}
