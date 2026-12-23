package client

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service"
)

// The cloud's own services are named under tau.<cloud>: cm certifies each name
// there on its own, beside the generated zone it certifies already.
func TestTheServicesZoneIsCertifiedNameByName(t *testing.T) {

	c := CertificateConfig{Zone: "g.example.io", Services: service.Zone("Example.com"), Wildcard: true}
	for name, in := range map[string]bool{
		"auth.tau.example.com": true,
		"plm.tau.example.com":  true,
		"tau.example.com":      false,
		"x.g.example.io":       true,
		"example.com":          false,
		"auth.example.com":     false,
	} {
		require.Equal(t, in, c.InZone(name), name)
	}
	require.Equal(t, "auth.tau.example.com", c.Served("auth.tau.example.com"), "a service's name is its own certificate")
	require.Equal(t, "*.g.example.io", c.Served("x.g.example.io"), "the generated zone keeps its wildcard")

	none := CertificateConfig{Zone: "g.example.io"}
	require.False(t, none.InZone("auth.tau.example.com"), "a node naming no cloud certifies no service name")
}

// Where the cloud answers with wildcards, every name a deployment's generated domain
// holds shares the domain's, in a region too, proved by DNS-01. Without them, or
// proving by HTTP-01, each name has its own.
func TestADeploymentsNamesShareItsDomainsWildcard(t *testing.T) {
	c := CertificateConfig{Zone: "g.example.io", Services: service.Zone("g.example.io"), Wildcard: true}
	for name, served := range map[string]string{
		"k3x9q2mf.g.example.io":             "*.g.example.io",
		"a1b2c3d4.k3x9q2mf.g.example.io":    "*.k3x9q2mf.g.example.io",
		"api.k3x9q2mf.g.example.io":         "*.k3x9q2mf.g.example.io",
		"a1b2c3d4.k3x9q2mf.eu.g.example.io": "*.k3x9q2mf.eu.g.example.io",
		"*.k3x9q2mf.g.example.io":           "*.k3x9q2mf.g.example.io",
		"auth.tau.g.example.io":             "auth.tau.g.example.io",
		"elsewhere.example.com":             "elsewhere.example.com",
		"g.example.io":                      "g.example.io",
	} {
		require.Equal(t, served, c.Served(name), name)
	}

	for _, each := range []CertificateConfig{
		{Zone: "g.example.io"},
		{Zone: "g.example.io", Challenge: ChallengeHTTP},
	} {
		for _, name := range []string{"k3x9q2mf.g.example.io", "a1b2c3d4.k3x9q2mf.g.example.io", "a1b2c3d4.k3x9q2mf.eu.g.example.io"} {
			require.Equal(t, name, each.Served(name), "%s, by %q", name, each.Challenge)
		}
	}

	// A CLOUD WHOSE SERVICES ZONE IS ITS ZONE has its services' names one label under
	// it, beside its deployments' labels, and its generated names still under theirs.
	same := CertificateConfig{Zone: "tau.example.io", Services: "tau.example.io"}
	require.Equal(t, "auth.tau.example.io", same.Served("auth.tau.example.io"))
	require.Equal(t, "api.k3x9q2mf.tau.example.io", same.Served("api.k3x9q2mf.tau.example.io"))
	same.Wildcard = true
	require.Equal(t, "*.tau.example.io", same.Served("auth.tau.example.io"))
	require.Equal(t, "*.k3x9q2mf.tau.example.io", same.Served("api.k3x9q2mf.tau.example.io"))
}
