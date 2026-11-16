package gitlab

import (
	"testing"

	"github.com/stretchr/testify/require"

	forge "github.com/taubyte/tau/services/forge/client"
)

func TestOAuthEndpointsAreTheHosts(t *testing.T) {
	d, err := New("gitlab.example.com")
	require.NoError(t, err)
	reg, err := forge.New(forge.Policy{}, forge.Binding{Host: "gitlab.example.com", Driver: d})
	require.NoError(t, err)
	o, err := reg.OAuth("gitlab.example.com")
	require.NoError(t, err)
	require.Equal(t, "https://gitlab.example.com/oauth/authorize", o.AuthorizeURL)
	require.Equal(t, "https://gitlab.example.com/oauth/token", o.TokenURL)
	require.Equal(t, "https://gitlab.example.com/oauth/authorize_device", o.DeviceURL)
}
