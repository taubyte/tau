package gateway

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	placements "github.com/taubyte/tau/services/placement/client"
)

// heldNames is a cm client holding certificates for its names.
type heldNames []string

func (h heldNames) Held() []string { return h }

// A gateway tells placement the domains it holds a certificate for, what it is
// handling and where clients reach it; with no certificates it places nothing.
func TestAGatewayReportsWhatItHoldsAndHandles(t *testing.T) {
	n := servicetest.As(servicetest.New(t, peertest.Net(t)), gatewayclient.Descriptor.Name)
	s := &Service{}
	s.handling.Add(2)
	got := reporting{s: s, h: n, certs: heldNames{"a.example.com", "b.example.com"}}.Report()
	require.Equal(t, 1.0, got.Room, "a gateway refuses nothing for want of room")
	require.Equal(t, uint64(2), got.Handling)
	require.Equal(t, []placements.Placement{{Resource: "a.example.com"}, {Resource: "b.example.com"}}, got.Placements)
	require.Equal(t, reporting{s: s, h: n}.Report().Placements, []placements.Placement(nil))
}
