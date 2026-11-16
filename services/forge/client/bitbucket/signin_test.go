package bitbucket

import (
	"testing"

	"github.com/stretchr/testify/require"

	forge "github.com/taubyte/tau/services/forge/client"
)

func TestOAuthEndpointsAreTheHosts(t *testing.T) {
	d, err := New("bitbucket.org")
	require.NoError(t, err)
	reg, err := forge.New(forge.Policy{}, forge.Binding{Host: "bitbucket.org", Driver: d})
	require.NoError(t, err)
	o, err := reg.OAuth("bitbucket.org")
	require.NoError(t, err)
	require.Equal(t, "https://bitbucket.org/site/oauth2/authorize", o.AuthorizeURL)
	require.Equal(t, "https://bitbucket.org/site/oauth2/access_token", o.TokenURL)
	require.Equal(t, "", o.DeviceURL)
}
