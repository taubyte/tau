package instance

import (
	"testing"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"
)

func TestTheTenancyIsCanonicalAndCheckedAtConstruction(t *testing.T) {
	c, err := Config{Services: []string{service.Manifests}, Tenancy: []string{"GitHub.com/Acme", "github.com/acme"}}.withDefaults(shipped())
	require.NoError(t, err)
	require.Equal(t, []string{"github.com/acme"}, c.Tenancy)

	_, err = Config{Services: []string{service.Manifests}, Tenancy: []string{"acme"}}.withDefaults(shipped())
	require.ErrorContains(t, err, "not a namespace")
}
