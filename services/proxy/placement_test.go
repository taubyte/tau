package proxy

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
)

// A proxy tells placement each socket it holds, where a client connects for it, the
// share of its node's ports still free, and the connections it is carrying.
func TestAProxyReportsItsSocketsAndPorts(t *testing.T) {
	require.Positive(t, ports(), "the node hands out no ports")
	s := &Service{served: map[string]*bound{
		"a": {socket: Socket{Host: "db.shop.example.com", Protocol: "postgres", Transport: "tcp", Port: 40001}},
		"b": {socket: Socket{}},
	}}
	s.handling.Add(3)
	h := servicetest.As(servicetest.New(t, peertest.Net(t)), proxyclient.Name)
	got := reporting{s: s, h: h, ports: 4}.Report()
	require.Equal(t, 0.75, got.Room, "a socket in use is a port not free")
	require.Equal(t, uint64(3), got.Handling)
	require.Equal(t, []placements.Placement{{Resource: "db.shop.example.com", Port: 40001, Protocol: "postgres", Transport: "tcp"}}, got.Placements)
	require.Equal(t, 0.0, reporting{s: s, h: h, ports: 1}.Report().Room, "room below nothing")
}
