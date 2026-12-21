package client

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/core/service"
)

// The cloud's own services are named under tau.<cloud> (D108): cm certifies each
// name there on its own, beside the generated zone it certifies already.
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
