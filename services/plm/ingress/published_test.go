package ingress

import (
	"testing"

	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/plm/clients"

	"github.com/stretchr/testify/require"
)

func TestWhatIsPublishedIsReadBackFromTheRegister(t *testing.T) {
	r, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	require.NoError(t, err)
	p := published{r}

	// A project nobody published has no deployments, and asking is not an error.
	got, err := p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, got)

	compiled := []byte(`{"object":{"id":"f7b64be8-ca2e-8dbd-8dcd-63a2e62fc1c6","name":"shop"}}`)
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
}

// Another plm node's jobs are what the routes ask when this one does not lead.
var _ Jobs = (*clients.BuildClient)(nil)
