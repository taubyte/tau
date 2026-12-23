package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTheServicesZoneIsUnderTheCloud(t *testing.T) {
	require.Equal(t, "tau.example.com", Zone("Example.com."))
	require.Empty(t, Zone(""))
}

// A CLOUD IS A DOMAIN: one whose zone a resolver would not ask for is refused,
// naming the label at fault.
func TestACloudWhoseZoneIsNoDomainIsRefused(t *testing.T) {
	for _, ok := range []string{"", "acme", "Example.com.", "tau.example.io", "a-b.c0", strings.Repeat("a", 63)} {
		require.NoError(t, CheckCloud(ok), ok)
	}
	for cloud, says := range map[string]string{
		strings.Repeat("a", 64):         `"` + strings.Repeat("a", 64) + `" is no DNS label`,
		"testx/sub":                     `"testx/sub" is no DNS label`,
		"a..b":                          `"" is no DNS label`,
		"-a.com":                        `"-a" is no DNS label`,
		"a-.com":                        `"a-" is no DNS label`,
		"a_b.com":                       `"a_b" is no DNS label`,
		strings.Repeat("abcdefgh.", 31): "longer than 253 characters",
	} {
		require.ErrorContains(t, CheckCloud(cloud), says, cloud)
	}
}
