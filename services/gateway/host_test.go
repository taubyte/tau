package gateway

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cm "github.com/taubyte/tau/services/cm/client"
	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

func TestAGatewayStartsFromItsNode(t *testing.T) {
	h := newHarnessWith(t, compiled(t), Config{CloudFqdn: "tau.example.io", MaxBody: 1 << 10, TLS: true}, setup{issuing: true})
	s := h.Gateway

	require.Equal(t, "tau.example.io", s.cfg.CloudFqdn, "the node's zone")
	require.Equal(t, int64(1<<10), s.cfg.MaxBody, "and its own section")
	require.NotNil(t, s.hosts)
	on, ok := s.workers.(placedWorkers)
	require.True(t, ok, "requests run on the workers the gateway's placement client names")
	require.IsType(t, &worker.Client{}, on.workers, "through the node's worker client")
	require.Equal(t, s.workers, s.admits, "and so is who may attach or pass a guard; a package's files are a worker's too")
	require.IsType(t, nodeBuses{}, s.buses, "the node's own bus, which a workload publishes to")
	require.IsType(t, &cm.Certificates{}, s.issuer, "a generated name is ordered through its own cm client")
	require.True(t, s.cfg.TLS, "served over TLS, as its section says")

	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "close is idempotent")
}

func TestAGatewayAloneTakesOnlyWhatItMust(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	s, err := New(in.For(t, gatewayclient.Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, gatewayclient.Descriptor.Name, s)
	require.IsType(t, nodeBuses{}, s.buses, "the bus is its node's own, beside nothing")
	require.NotNil(t, s.admits, "admission is a worker's over p2p, wherever one runs")
	require.Nil(t, s.issuer, "a cloud that issues nothing")
	require.False(t, s.cfg.TLS)
}

func TestAGatewayRefusesWhatItCannotStartWith(t *testing.T) {
	start := func(section func(any) error) error {
		in := servicetest.New(t, peertest.Net(t))
		in.Configure(gatewayclient.Descriptor.Name, section)
		s, err := New(in.For(t, gatewayclient.Descriptor.Name))
		if err != nil {
			return err
		}
		t.Cleanup(func() { s.Close() })
		return s.Start(t.Context())
	}
	require.ErrorIs(t, start(section(Config{}, true)), cm.ErrNoZone, "a cloud issuing certificates names the zone they are for")
	require.ErrorContains(t, start(func(any) error { return errors.New("no such key") }), "no such key")
	require.Error(t, start(section(Config{MaxHosts: -1}, false)), "a section that does not validate")
	require.Error(t, start(section(Config{MaxProjects: -1}, false)), "a cache bound of less than nothing")
}

func TestAGatewayNeverStartedClosesCleanly(t *testing.T) {
	s, err := New(servicetest.As(servicetest.New(t, peertest.Net(t)), gatewayclient.Descriptor.Name))
	require.NoError(t, err)
	require.NoError(t, s.Close())
}

var _ io.Closer = (*Service)(nil)
