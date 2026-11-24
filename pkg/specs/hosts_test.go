package specs_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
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

	// A generated name: what is here is the project's own portion, and it says
	// the cloud's fqdn is still missing rather than presenting a partial name
	// as a whole one.
	var generated []specs.Host
	for _, h := range hosts {
		if h.Generated {
			generated = append(generated, h)
		}
	}
	require.NotEmpty(t, generated)
	for _, h := range generated {
		require.NotContains(t, h.Fqdn, "example.com")
		require.Contains(t, h.Fqdn, ".", "a label plus the project's own")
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
		require.Equal(t, h.Name, r.String("name"))
	}
}

// The ids below are real-looking CIDs: tcc decides what is a resource from the id,
// so a made-up one is walked past and the object reads as empty.

func TestANameInjectedOntoNothingIsNotReported(t *testing.T) {
	p, err := specs.Load([]byte(`{
		"object":{"id":"09b83a85-a957-8020-b4be-3f4bc085572b","zone":{"6dfadd7a-8f79-882d-b5d2-099f33c4c7d8":{
			"name":"shop","fqdn":"shop.example",
			"inject":[{"name":"www","to":{"kind":"gateway","gateway":"a-gateway-not-in-this-project"}}]
		}}},
		"indexes":{"projects/09b83a85-a957-8020-b4be-3f4bc085572b/zone/shop/links":[
			"branches/main/projects/09b83a85-a957-8020-b4be-3f4bc085572b/zone/6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"]}}`))
	require.NoError(t, err)
	require.Empty(t, p.Hosts())
	require.Len(t, p.Zones(), 1, "while the zone is still answered")
}

func TestAHostInsideANamespaceReportsTheScopeByName(t *testing.T) {
	p, err := specs.Load([]byte(`{
		"object":{"id":"09b83a85-a957-8020-b4be-3f4bc085572b",
			"namespace":{"56e6b10b-ecca-8776-839b-68694a98fe30":{"name":"shop","gateway":{"6dfadd7a-8f79-882d-b5d2-099f33c4c7d8":{
				"name":"inner"}}}}},
		"indexes":{
			"projects/09b83a85-a957-8020-b4be-3f4bc085572b/namespace/shop/links":[
				"branches/main/projects/09b83a85-a957-8020-b4be-3f4bc085572b/namespace/56e6b10b-ecca-8776-839b-68694a98fe30"],
			"projects/09b83a85-a957-8020-b4be-3f4bc085572b/namespace/56e6b10b-ecca-8776-839b-68694a98fe30/gateway/inner/links":[
				"branches/main/projects/09b83a85-a957-8020-b4be-3f4bc085572b/namespace/56e6b10b-ecca-8776-839b-68694a98fe30/gateway/6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"],
			"generated/09b83a85-a957-8020-b4be-3f4bc085572b/inner/links":[
				"branches/main/projects/09b83a85-a957-8020-b4be-3f4bc085572b/namespace/56e6b10b-ecca-8776-839b-68694a98fe30/gateway/6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"]}}`))
	require.NoError(t, err)

	hosts := p.Hosts()
	require.Len(t, hosts, 1)
	require.Equal(t, []string{"shop"}, hosts[0].Scope)
	require.True(t, hosts[0].Generated)

	_, _, err = p.Resource(hosts[0].Scope, hosts[0].Kind, hosts[0].Name)
	require.NoError(t, err)
}

// A host is complete in a cloud: its own name when its zone is the project's, the
// cloud's zone appended when generated, and nothing when there is no zone to append.
func TestAHostIsCompleteInACloud(t *testing.T) {
	require.Equal(t, "db.example.com", specs.Host{Fqdn: "db.example.com"}.In("tau.example.io"))
	require.Equal(t, "db.shop.tau.example.io", specs.Host{Fqdn: "db.shop", Generated: true}.In("tau.example.io"))
	require.Empty(t, specs.Host{Fqdn: "db.shop", Generated: true}.In(""))
	require.Equal(t, "db.shop.tau.example.io", specs.Host{Fqdn: "db.shop", Generated: true}.In(" Tau.Example.IO. "), "spelled as cm allocates it")
	require.Empty(t, specs.Host{Fqdn: "db.shop", Generated: true}.In("."))
}

func TestAnInjectedNameCarriesTheServiceItsZoneSays(t *testing.T) {
	p := loadFixture(t, "../../instance/dream/projects/with/proxy", "", "main")

	var raw []specs.Host
	for _, h := range p.Hosts() {
		if h.Kind == "proxy" && h.Name == "raw" {
			raw = append(raw, h)
		}
	}
	require.Len(t, raw, 2, "the generated name and the injected one")
	for _, h := range raw {
		if h.Generated {
			require.Empty(t, h.Srv, "no zone speaks for the generated name")
			continue
		}
		require.Equal(t, "raw.example.com", h.Fqdn)
		require.Equal(t, "http", h.Srv)
	}
}
