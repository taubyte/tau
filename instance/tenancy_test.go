package instance

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTheTenancyIsCanonicalAndCheckedAtConstruction(t *testing.T) {
	c, err := Config{Services: []string{"stats"}, Tenancy: []string{"GitHub.com/Acme", "github.com/acme"}}.withDefaults(shipped())
	require.NoError(t, err)
	require.Equal(t, []string{"github.com/acme"}, c.Tenancy)

	_, err = Config{Services: []string{"stats"}, Tenancy: []string{"acme"}}.withDefaults(shipped())
	require.ErrorContains(t, err, "not a namespace")
}
