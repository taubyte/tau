package specs_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

func TestEveryNameTheProjectAnswersOn(t *testing.T) {
	hosts := load(t).Hosts()
	require.NotEmpty(t, hosts)

	by := map[string]specs.Host{}
	for _, h := range hosts {
		by[h.Fqdn] = h
	}

	// A zone the project declares: the name is complete.
	shop, ok := by["shop.example.com"]
	require.True(t, ok, "%+v", hosts)
	require.False(t, shop.Generated)
	require.Equal(t, "gateway", shop.Kind)
	require.Equal(t, "shop", shop.Name)
	require.Empty(t, shop.Scope)

	require.Contains(t, by, "api.example.com")
	require.Contains(t, by, "ask.example.com")

	// A generated name: what is here is the resource's label alone, and it says
	// the rest is the deployment's to add rather than presenting a partial name
	// as a whole one.
	var generated []specs.Host
	for _, h := range hosts {
		if h.Generated {
			generated = append(generated, h)
		}
	}
	require.NotEmpty(t, generated)
	for _, h := range generated {
		require.Len(t, h.Fqdn, schema.GeneratedLabelLength, "%+v", h)
		require.NotContains(t, h.Fqdn, ".", "%+v", h)
	}

	// The proxy answers on a name too, which is what makes a postgres
	// reachable from outside at all.
	var kinds []string
	for _, h := range hosts {
		kinds = append(kinds, h.Kind)
	}
	require.Contains(t, kinds, "proxy")
}

func TestAHostAddressesSomethingThatCanBeLookedUp(t *testing.T) {
	p := load(t)

	for _, h := range p.Hosts() {
		r, _, err := p.Resource(h.Scope, h.Kind, h.Name)
		require.NoError(t, err, "%+v", h)
		require.Equal(t, h.Name, nameOf(h.Kind, r))
	}
}

// The ids below are real-looking CIDs: tcc decides what is a resource from the id,
// so a made-up one is walked past and the object reads as empty.

func TestANameInjectedOntoNothingIsNotReported(t *testing.T) {
	const project, zone = "09b83a85-a957-8020-b4be-3f4bc085572b", "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"
	p, err := published(t, indexed(&pb.Root{Id: project, Zone: map[string]*pb.Zone{zone: {
		Name: "shop", Fqdn: "shop.example", Type: "hosted",
		Inject: []*pb.ZoneInjectEntry{{Name: "www", To: &pb.ZoneInjectEntryTo{Kind: "gateway", Gateway: "a-gateway-not-in-this-project"}}},
	}}}, map[string][]string{"projects/" + project + "/zone/shop/links": {"branches/main/projects/" + project + "/zone/" + zone}}))
	require.NoError(t, err)
	require.Empty(t, p.Hosts())
	require.Len(t, p.Zones(), 1, "while the zone is still answered")
}

func TestAHostInsideANamespaceReportsTheScopeByName(t *testing.T) {
	const (
		project   = "09b83a85-a957-8020-b4be-3f4bc085572b"
		namespace = "56e6b10b-ecca-8776-839b-68694a98fe30"
		gateway   = "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"
	)
	p, err := published(t, indexed(&pb.Root{Id: project, Namespace: map[string]*pb.Namespace{namespace: {
		Name: "shop", Gateway: map[string]*pb.Gateway{gateway: {Name: "inner", Routing: "routes"}},
	}}}, map[string][]string{
		"projects/" + project + "/namespace/shop/links": {"branches/main/projects/" + project + "/namespace/" + namespace},
		"projects/" + project + "/namespace/" + namespace + "/gateway/inner/links": {
			"branches/main/projects/" + project + "/namespace/" + namespace + "/gateway/" + gateway},
		"generated/" + project + "/inner/links": {
			"branches/main/projects/" + project + "/namespace/" + namespace + "/gateway/" + gateway},
	}))
	require.NoError(t, err)

	hosts := p.Hosts()
	require.Len(t, hosts, 1)
	require.Equal(t, []string{"shop"}, hosts[0].Scope)
	require.True(t, hosts[0].Generated)

	_, _, err = p.Resource(hosts[0].Scope, hosts[0].Kind, hosts[0].Name)
	require.NoError(t, err)
}

// A host is complete in a place: its own name when its zone is the project's, and
// for a generated one its label under the deployment's and the region's, in the
// cloud's zone. Nothing when a part is missing or is no DNS label.
func TestAHostIsCompleteInAPlace(t *testing.T) {
	at := specs.Place{Deployment: "k3x9q2mf", Cloud: "tau.example.io."}
	generated := specs.Host{Fqdn: "1a2b3c4d", Generated: true}

	require.Equal(t, "db.example.com", specs.Host{Fqdn: "db.example.com"}.In(at))
	require.Equal(t, "1a2b3c4d.k3x9q2mf.tau.example.io", generated.In(at), "a cloud with no regions names none")

	at.Region = schema.DefaultRegion
	require.Equal(t, "1a2b3c4d.k3x9q2mf.tau.example.io", generated.In(at), "the one region of a build with none is not named")
	at.Region = "eu-west"
	require.Equal(t, "1a2b3c4d.k3x9q2mf.eu-west.tau.example.io", generated.In(at))

	for _, broken := range []specs.Place{
		{Deployment: "k3x9q2mf"},
		{Cloud: "tau.example.io"},
		{Deployment: "k3x.9q2mf", Cloud: "tau.example.io"},
		{Deployment: "-k3x9q2mf", Cloud: "tau.example.io"},
		{Deployment: "k3x_9q2mf", Cloud: "tau.example.io"},
		{Deployment: "K3x9q2mf", Cloud: "tau.example.io"},
		{Deployment: "k3x9q2mf", Region: "eu_west", Cloud: "tau.example.io"},
		{Deployment: strings.Repeat("a", 64), Cloud: "tau.example.io"},
	} {
		require.Empty(t, generated.In(broken), "%+v", broken)
	}
}

// A generated name is found among the names a deployment was published with: the
// one its label begins under the cloud's zone, never an injected name that happens
// to begin with it.
func TestAHostIsFoundAmongThePublishedNames(t *testing.T) {
	generated := specs.Host{Fqdn: "1a2b3c4d", Generated: true}
	published := []string{"1a2b3c4d.example.com", "1a2b3c4d.k3x9q2mf.tau.example.io", "ffffffff.k3x9q2mf.tau.example.io"}

	require.Equal(t, "1a2b3c4d.k3x9q2mf.tau.example.io", generated.Among(published, "tau.example.io."))
	require.Empty(t, generated.Among(published, ""), "no zone, no generated name")
	require.Empty(t, generated.Among(published[:1], "tau.example.io"))
	require.Equal(t, "db.example.com", specs.Host{Fqdn: "db.example.com"}.Among(nil, "tau.example.io"))
}

func TestAProxyAnswersOnItsGeneratedNameAndTheOneItsZoneInjects(t *testing.T) {
	p := loadFixture(t, "../../instance/dream/projects/with/proxy/raw", "", "main")

	var injected []string
	generated := 0
	for _, h := range p.Hosts() {
		switch {
		case h.Kind != "proxy" || h.Name != "raw":
		case h.Generated:
			generated++
		default:
			injected = append(injected, h.Fqdn)
		}
	}
	require.Equal(t, 1, generated)
	require.Equal(t, []string{"raw.example.com"}, injected)
}

func TestAProxysLifetimeIsWhatItsAuthorWrote(t *testing.T) {
	p := loadFixture(t, "../../instance/dream/projects/with/proxy/raw", "", "main")
	r, _, err := p.Resource(nil, specs.KindProxy, "raw")
	require.NoError(t, err)
	life := specs.ReadProxy(r).Lifetime
	require.NotNil(t, life.Idle)
	require.NotNil(t, life.Max)
	require.Equal(t, 10*time.Minute, *life.Idle)
	require.Equal(t, 24*time.Hour, *life.Max)
}
