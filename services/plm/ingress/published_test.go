package ingress

import (
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	manifestsService "github.com/taubyte/tau/services/manifests"
	manifests "github.com/taubyte/tau/services/manifests/client"
	plmclient "github.com/taubyte/tau/services/plm/client"
)

func TestWhatIsPublishedIsReadBackFromTheRegister(t *testing.T) {
	r, err := manifestsService.NewState(manifestsService.WithStore(manifestsService.NewMemStore()))
	require.NoError(t, err)
	p := published{r}

	// A project nobody published has no deployments, and asking is not an error.
	got, err := p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Empty(t, got)

	compiled, err := specs.Encode(&pb.Compiled{Object: &pb.Root{Id: "f7b64be8-ca2e-8dbd-8dcd-63a2e62fc1c6", Name: "shop"}})
	require.NoError(t, err)
	_, err = r.Publish(t.Context(), manifests.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(t, err)

	got, err = p.Environments(t.Context(), "shop")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, got)
	read, err := p.Compiled(t.Context(), "shop", "prod")
	require.NoError(t, err)
	require.Equal(t, compiled, read)
	_, err = p.Compiled(t.Context(), "shop", "preview")
	require.Error(t, err)
}

// Another plm node's jobs are what the routes ask when this one does not lead.
var _ Jobs = (*plmclient.BuildClient)(nil)
