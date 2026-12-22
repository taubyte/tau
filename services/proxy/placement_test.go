package proxy

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	placements "github.com/taubyte/tau/services/placement/client"
	proxyclient "github.com/taubyte/tau/services/proxy/client"
)

// A proxy tells placement each socket it holds, under its SRV id and every name a
// client resolves it by, the share of its node's ports still free, and the
// connections it is carrying.
func TestAProxyReportsItsSocketsAndPorts(t *testing.T) {
	require.Positive(t, ports(), "the node hands out no ports")
	names := []string{"db.shop.example.com", "pg.example.com"}
	s := &Service{served: map[string]*bound{
		"a": {socket: Socket{ID: "s7v2k4qa", Host: names[0], Names: names, Protocol: "postgres", Transport: "tcp", Port: 40001}},
		"b": {socket: Socket{ID: "q4m7x2ka", Protocol: "redis", Transport: "tcp", Port: 40002}},
		"c": {socket: Socket{}},
	}}
	s.handling.Add(3)
	h := servicetest.As(servicetest.New(t, peertest.Net(t)), proxyclient.Name)
	got := reporting{s: s, h: h, ports: 4}.Report()
	require.Equal(t, 0.5, got.Room, "a socket in use is a port not free")
	require.Equal(t, uint64(3), got.Handling)
	require.Equal(t, []placements.Placement{
		{Resource: "q4m7x2ka", Port: 40002, Protocol: "redis", Transport: "tcp"},
		{Resource: "s7v2k4qa", Port: 40001, Protocol: "postgres", Transport: "tcp"},
		{Resource: "db.shop.example.com", Port: 40001, Protocol: "postgres", Transport: "tcp"},
		{Resource: "pg.example.com", Port: 40001, Protocol: "postgres", Transport: "tcp"},
	}, got.Placements, "a socket with no name is found by its id alone")
	require.Equal(t, 0.0, reporting{s: s, h: h, ports: 1}.Report().Room, "room below nothing")
}
