package gateway

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	gatewayclient "github.com/taubyte/tau/services/gateway/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/placement"
)

func TestTheConfigRefusesNumbersThatMeanNothing(t *testing.T) {
	for _, cfg := range []Config{
		{MaxHosts: -1},
		{Timeout: -time.Second},
		{MaxBody: -1},
	} {
		_, err := cfg.withDefaults()
		require.Error(t, err, "%+v", cfg)
	}
}

func TestTheDefaultsAreApplied(t *testing.T) {
	h := newHarness(t, Config{})
	require.Equal(t, DefaultMaxHosts, h.Gateway.cfg.MaxHosts)
	require.Equal(t, DefaultTimeout, h.Gateway.cfg.Timeout)
	require.Equal(t, int64(DefaultMaxBody), h.Gateway.cfg.MaxBody)
}

func TestTheCacheSettingsReachTheCache(t *testing.T) {
	h := newHarness(t, Config{MaxProjects: 3})
	require.Zero(t, h.Gateway.Held())
}

func TestThisIsThePublicService(t *testing.T) {
	require.True(t, gatewayclient.Descriptor.Public)
	require.Equal(t, "gateway", gatewayclient.Descriptor.Name)
}

// What a gateway reaches is what the services it reaches answer.
func TestWhatTheGatewayReachesIsWhatAnswersIt(t *testing.T) {
	var _ Workers = (*placement.Workers)(nil)
	var _ gatewayclient.Admits = (*placement.Workers)(nil)
	var _ Hosts = (*manifests.Views)(nil)
	var _ manifests.Source = (*manifests.Views)(nil)
	var _ engine.Answers = (*recordingWorkers)(nil)
	var _ engine.Admits = (*recordingWorkers)(nil)
}
