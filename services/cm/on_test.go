package cm

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/core/service"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// sectioned is a host whose config is the section a node hands a service, decoded
// by yaml as a node decodes it.
func sectioned(t *testing.T, mn *taupeer.Mocknet, section map[string]any, running ...service.Running) hosting {
	t.Helper()
	i := newInstance(t, mn, t.TempDir())
	i.config = func(into any) error {
		raw, err := yaml.Marshal(section)
		if err != nil {
			return err
		}
		return yaml.Unmarshal(raw, into)
	}
	return hosting{instance: i, running: running}
}

// configured is the section h's config gives cm's helpers.
func configured(t *testing.T, h hosting) cmclient.HostConfig {
	t.Helper()
	var at cmclient.HostConfig
	require.NoError(t, h.Config(&at))
	return at
}

// issued is the certificates a public service on h serves with.
func issued(t *testing.T, h hosting) (*cmclient.Certificates, error) {
	t.Helper()
	return cmclient.New(h.Peer()).Issued(configured(t, h), h.Cloud())
}

func issuingCM(extra map[string]any) map[string]any {
	acme := map[string]any{"enabled": true}
	for k, v := range extra {
		acme[k] = v
	}
	return map[string]any{"certificate": map[string]any{"acme": acme}}
}

// A cloud ordering nothing still serves what a project uploaded: a service gets a
// client that orders nothing and answers no CA.
func TestACloudOrderingNothingGivesAServiceUploadsOnly(t *testing.T) {
	mn := peertest.Net(t)
	h := sectioned(t, mn, map[string]any{"cloudfqdn": "tau.example"})
	c, err := issued(t, h)
	require.NoError(t, err)
	require.NotNil(t, c)
	t.Cleanup(func() { c.Close() })
	require.False(t, c.Ordering())
	_, err = c.Certificate(t.Context(), "a.tau.example")
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	_, err = c.Challenge(t.Context(), "a.tau.example", "tok")
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	challenges, err := cmclient.New(h.Peer()).Challenges(t.Context(), configured(t, h), h)
	require.NoError(t, err)
	require.Nil(t, challenges)

	bare, err := issued(t, sectioned(t, mn, nil))
	require.NoError(t, err)
	require.Nil(t, bare, "a node told no zone has nothing to serve")
}

func TestAServiceTakingCertificatesNeedsTheZone(t *testing.T) {
	mn := peertest.Net(t)
	_, err := issued(t, sectioned(t, mn, map[string]any{"cm": issuingCM(nil)}))
	require.ErrorIs(t, err, cmclient.ErrNoZone)
}

func TestAServiceBuildsItsOwnClient(t *testing.T) {
	mn := peertest.Net(t)
	h := sectioned(t, mn, map[string]any{"cloudfqdn": "tau.example", "cm": issuingCM(nil)})
	c, err := issued(t, h)
	require.NoError(t, err)
	require.NotNil(t, c.TLSConfig().GetCertificate)
	require.NoError(t, c.Close())
}

func TestAClientWhoseConfigFailsIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	half := sectioned(t, mn, map[string]any{"cloudfqdn": "tau.example", "cm": issuingCM(map[string]any{"eab": map[string]any{"kid": "half"}})})
	_, err := issued(t, half)
	require.ErrorContains(t, err, "external account binding")
}

func TestTheResolverAProofIsLookedUpThroughIsConfig(t *testing.T) {
	mn := peertest.Net(t)
	r, err := resolverOf(cmclient.Config{})
	require.NoError(t, err)
	require.Same(t, net.DefaultResolver, r, "empty is the machine's own")

	r, err = resolverOf(cmclient.Config{Resolver: "127.0.0.1:5353"})
	require.NoError(t, err)
	require.IsType(t, &net.Resolver{}, r)

	_, err = resolverOf(cmclient.Config{Resolver: "no port"})
	require.ErrorContains(t, err, "not a host:port")

	refused := hosting{instance: zoned(t, mn, cmclient.Config{Resolver: "no port"})}
	require.ErrorContains(t, refusal(t, refused), "not a host:port")
}
