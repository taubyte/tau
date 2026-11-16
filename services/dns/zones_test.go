package dns

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/specs"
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

// zoneOf is a zone at apex with lines, and its resolver when one is named.
func zoneOf(apex, resolver string, lines ...string) map[string]any {
	z := map[string]any{"name": "own", "fqdn": apex}
	if len(lines) > 0 {
		records := make([]any, 0, len(lines))
		for _, l := range lines {
			records = append(records, l)
		}
		z["records"] = records
	}
	if resolver != "" {
		z["resolver"] = map[string]any{"name": resolver}
	}
	return z
}

// compiledWith is a compiled project declaring zone z, as manifests holds it.
func compiledWith(t testing.TB, z map[string]any) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"object": map[string]any{
			"id": projectID, "name": "shop",
			"zone": map[string]any{zoneID: z},
		},
		"indexes": map[string]any{
			"projects/" + projectID + "/zone/" + z["name"].(string) + "/links": []any{
				"branches/main/projects/" + projectID + "/zone/" + zoneID},
		},
	})
	require.NoError(t, err)
	return raw
}

// holding is the worker beside dns: the projects it holds, or an error reading any.
type holding struct {
	mu       sync.Mutex
	projects map[string]*specs.Project
	held     []string
	err      error
}

func (h *holding) At(_ context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.err != nil {
		return nil, manifests.Pointer{}, h.err
	}
	p, ok := h.projects[at.String()]
	if !ok {
		return nil, manifests.Pointer{}, errors.New("not held here")
	}
	return p, manifests.Pointer{}, nil
}

func (h *holding) Placements() []string { return h.held }

func (h *holding) fail(err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.err = err
}

func (*holding) Descriptor() service.Descriptor { return service.Descriptor{} }
func (*holding) Start(context.Context) error    { return nil }
func (*holding) Close() error                   { return nil }

// zoned is dns answering c beside a worker holding a project that declares z,
// published so manifests names its apex, with a worker on the network answering
// its resolver from r when there is one.
func zoned(t *testing.T, c *cloud, z map[string]any, r *asked) (*Service, *holding) {
	t.Helper()
	l := newLAN(t)
	compiled := compiledWith(t, z)
	manifeststest.Serve(t, l.instance(t)).Publish(t, manifests.Publication{
		Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled, Hosts: []string{z["fqdn"].(string)},
	})
	proj, err := specs.Load(compiled)
	require.NoError(t, err)
	beside := &holding{projects: map[string]*specs.Project{projectID + "/prod": proj}, held: []string{projectID + "/prod"}}
	if r != nil {
		workertest.Serve(t, l.instance(t), r)
	}
	s, _ := l.dns(t, c, hostConfig{Config: Config{NodeZone: "nodes.example.com"}}, beside)
	return s, beside
}

func zoning(t *testing.T, apex string, lines ...string) (*Service, *holding) {
	t.Helper()
	return zoned(t, &cloud{}, zoneOf(apex, "", lines...), nil)
}

// TestATYPETHISSERVERCANNOTROUTE is the whole point: no amount of discovery
// produces an MX, and a project that moved its domain here and lost its mail
// has not moved its domain.
func TestAZoneAnswersTypesRoutingCannot(t *testing.T) {
	s, _ := zoning(t, "example.com",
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
	s, _ := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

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
	s, _ := zoned(t, serving("shop.example.com", node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9"}}),
		zoneOf("example.com", "", "shop 300 IN A 1.2.3.4"), nil)

	reply := s.Answer(query("shop.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "1.2.3.4", reply.Answer[0].(*dns.A).A.String(),
		"the authored record, not the node serving the name")
}

// TestANAMEWITHNORECORDOFTHATTYPEEXISTS. NOERROR with no records says "no A
// here"; SERVFAIL would say this server is broken and send the resolver away.
func TestANameDeclaredAtAnotherTypeIsNoerrorAndEmpty(t *testing.T) {
	s, _ := zoning(t, "example.com", "@ 3600 IN MX 10 mail.example.com.")

	reply := s.Answer(query("example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode, "the name exists and has no A")
	require.Empty(t, reply.Answer)
}

// TestANAMENOZONEDECLARESISSTILLSERVFAIL, because nothing is serving it.
func TestANameNoZoneDeclaresFallsThrough(t *testing.T) {
	s, _ := zoning(t, "example.com", "www 300 IN A 1.2.3.4")

	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("other.example.com", dns.TypeA)).Rcode)
}

// TestONETYPODOESNOTTAKEAZONEOFFTHEAIR. The author is the only party who can
// fix either, and one record missing is better than all of them.
func TestAnUnparseableLineIsSkippedAndTheRestAreServed(t *testing.T) {
	s, _ := zoning(t, "example.com",
		"this is not a resource record at all",
		"www 300 IN A 1.2.3.4",
	)

	reply := s.Answer(query("www.example.com", dns.TypeA))
	require.Len(t, reply.Answer, 1, "the good line still answers")
}

// TestASOURCETHATFAILEDISNOTANANSWER, and the query falls through to routing
// rather than being served as if the zone were empty.
func TestAZoneSourceThatErrorsFallsThrough(t *testing.T) {
	s, beside := zoning(t, "example.com", "www 300 IN A 1.2.3.4")
	beside.fail(context.DeadlineExceeded)

	require.Equal(t, dns.RcodeServerFailure, s.Answer(query("www.example.com", dns.TypeA)).Rcode)
}

// TestNOZONESOURCEATALL answers exactly what it could before, which is what
// makes this additive.
func TestAServerWithNoZoneSourceStillRoutes(t *testing.T) {
	s := newService(t, serving("shop.example.com",
		node{Peer: peerNamed(t, "n"), Addresses: []string{"203.0.113.9"}}), withZone)

	reply := s.Answer(query("shop.example.com", dns.TypeA))
	require.Equal(t, dns.RcodeSuccess, reply.Rcode)
	require.Len(t, reply.Answer, 1)
	require.Equal(t, "203.0.113.9", reply.Answer[0].(*dns.A).A.String())
}
