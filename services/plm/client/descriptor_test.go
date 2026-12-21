package client

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

func TestBothServiceBlocksDeriveOneProtocolID(t *testing.T) {
	require.Equal(t, Protocol, rpc.Protocol(plmv1connect.QueueServiceName))
	require.Equal(t, Protocol, rpc.Protocol(plmv1connect.JobServiceName))
	require.EqualValues(t, "/tau/plm/v1", Protocol)
}

func TestOnlyBuildFacesTheInternetAndEachServesItsOwn(t *testing.T) {
	require.True(t, Descriptor.Public)
	require.Equal(t, Protocol, Descriptor.Protocol, "plm serves the queue and the job API to other plm nodes")

	require.False(t, builderclient.Descriptor.Public)
	require.Equal(t, builderclient.Protocol, builderclient.Descriptor.Protocol, "a builder serves its own protocol, over p2p alone")
	require.NotEqual(t, Descriptor.Protocol, builderclient.Descriptor.Protocol)

	require.NotEqual(t, Descriptor.Name, builderclient.Descriptor.Name)
	require.NotEmpty(t, Descriptor.Name)
	require.NotEmpty(t, builderclient.Descriptor.Name)
}

func TestQueueDomainIsTheLiteralTheProtoFixes(t *testing.T) {
	require.Equal(t, "plm/queue", QueueDomain)
}
