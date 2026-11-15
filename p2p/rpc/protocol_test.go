package rpc_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1/authv1connect"
	"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect"
)

// The protocol ids are asserted against the generated names, so a package
// rename fails in exactly one place.
func TestProtocolIsTheProtoPackage(t *testing.T) {
	require.EqualValues(t, "/tau/auth/v1", rpc.Protocol(authv1connect.IdentityServiceName))
	require.EqualValues(t, "/tau/plm/v1", rpc.Protocol(plmv1connect.QueueServiceName))

	// Every service block in one package derives the same id — the id names
	// the listener, and the blocks share one.
	require.Equal(t,
		rpc.Protocol(plmv1connect.QueueServiceName),
		rpc.Protocol(plmv1connect.JobServiceName))
}
