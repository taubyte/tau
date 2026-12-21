package manifests

import (
	"context"
	"testing"

	"github.com/taubyte/tau/services/manifests/client"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/storekey"
)

func TestAHostNameCannotAddressAnotherProjectsRow(t *testing.T) {
	reg, err := NewState(WithStore(NewMemStore()))
	require.NoError(t, err)

	_, _, err = reg.ResolveHost(context.Background(), "../p/victim/prod")
	require.ErrorIs(t, err, client.ErrNoHost, "a name holding the separator is no name")

	_, _, err = reg.ResolveHost(context.Background(), "..")
	require.ErrorIs(t, err, storekey.ErrNotCanonical,
		"a Host header must not address a row of another kind")
}

func TestAPublishCannotClaimANameThatIsAnotherRow(t *testing.T) {
	reg, err := NewState(WithStore(NewMemStore()))
	require.NoError(t, err)

	for name, want := range map[string]error{"../p/victim/prod": client.ErrSeparator, "..": storekey.ErrNotCanonical} {
		_, err = reg.Publish(context.Background(), client.Publication{
			Project: "attacker", Environment: "prod", Revision: 1,
			Compiled: []byte(`{"object":{"id":"x","name":"attacker"}}`),
			Hosts:    []string{name},
		})
		require.ErrorIs(t, err, want, "a declared host must not write over another project's pointer")
	}
	_, err = reg.Resolve(context.Background(), "attacker", "prod")
	require.ErrorIs(t, err, client.ErrNotPublished)
}
