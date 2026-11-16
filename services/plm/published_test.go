package plm

import (
	"context"
	"errors"
	"testing"

	"github.com/taubyte/tau/services/manifests"

	"github.com/stretchr/testify/require"
)

func TestWhatIsPublishedIsReadBackFromTheRegister(t *testing.T) {
	r, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	require.NoError(t, err)
	p := published{table: func(context.Context) (manifests.Table, error) { return r, nil }}

	// A project nobody published has no deployments, and asking is not an error.
	got, err := p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, got)

	compiled := []byte(`{"object":{"id":"QmXnnyufdzAWL5CqZ2RnSNgPbvCc1ALT73s6epPrRnZ1Zd","name":"shop"}}`)
	_, err = r.Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)

	got, err = p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, got)
	read, err := p.Compiled(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.JSONEq(t, string(compiled), string(read))
	_, err = p.Compiled(t.Context(), "shop", "preview")
	require.Error(t, err)

	// With no manifests to ask, it fails rather than answering nothing.
	gone := errors.New("no register is reachable")
	none := published{table: func(context.Context) (manifests.Table, error) { return nil, gone }}
	_, err = none.Environments(t.Context(), "shop")
	require.ErrorIs(t, err, gone)
	_, err = none.Compiled(t.Context(), "shop", "prod")
	require.ErrorIs(t, err, gone)
}
