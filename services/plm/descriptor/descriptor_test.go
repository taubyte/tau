package descriptor

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

func TestBothServiceBlocksDeriveOneProtocolID(t *testing.T) {
	require.Equal(t, Protocol, rpc.Protocol(plmv1connect.QueueServiceName))
	require.Equal(t, Protocol, rpc.Protocol(plmv1connect.JobServiceName))
	require.EqualValues(t, "/tau/plm/v1", Protocol)
}

func TestOnlyBuildFacesTheInternetAndEachServesItsOwn(t *testing.T) {
	require.True(t, PLM.Public)
	require.Equal(t, Protocol, PLM.Protocol, "plm serves the queue and the job API to other plm nodes")

	require.False(t, Builder.Public)
	require.Equal(t, BuilderProtocol, Builder.Protocol, "a builder serves its own protocol, over p2p alone")
	require.NotEqual(t, PLM.Protocol, Builder.Protocol)

	require.NotEqual(t, PLM.Name, Builder.Name)
	require.NotEmpty(t, PLM.Name)
	require.NotEmpty(t, Builder.Name)
}

func TestQueueDomainIsTheLiteralTheProtoFixes(t *testing.T) {
	require.Equal(t, "plm/queue", QueueDomain)
}
