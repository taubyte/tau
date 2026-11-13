package cm

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// The cloud's own services are named under tau.<cloud> (D108): cm certifies each
// name there on its own, beside the generated zone it certifies already.
func TestTheServicesZoneIsCertifiedNameByName(t *testing.T) {
	require.Equal(t, "tau.example.com", ServicesZone("Example.com."))
	require.Empty(t, ServicesZone(""))

	c := CertificateConfig{Zone: "g.example.io", Services: ServicesZone("Example.com"), Wildcard: true}
	for name, in := range map[string]bool{
		"auth.tau.example.com": true,
		"plm.tau.example.com":  true,
		"tau.example.com":      false,
		"x.g.example.io":       true,
		"example.com":          false,
		"auth.example.com":     false,
	} {
		require.Equal(t, in, c.inZone(name), name)
	}
	require.Equal(t, "auth.tau.example.com", c.served("auth.tau.example.com"), "a service's name is its own certificate")
	require.Equal(t, "*.g.example.io", c.served("x.g.example.io"), "the generated zone keeps its wildcard")

	none := CertificateConfig{Zone: "g.example.io"}
	require.False(t, none.inZone("auth.tau.example.com"), "a node naming no cloud certifies no service name")
}
