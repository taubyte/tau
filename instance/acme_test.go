package instance

import (
	"crypto/tls"
	"testing"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/services/cm"
)

func TestACloudIssuingCertificatesNeedsItsZoneAndAWorkableConfig(t *testing.T) {
	mn := peertest.Net(t)
	on := cm.Config{Certificate: cm.CertificateConfig{ACME: certificate.ACME{Enabled: true}}}

	// A GATEWAY with no zone cannot say what it issues, and cm keeps nothing for it.
	edge, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.Stats, service.Gateway}, Sections: map[string]any{service.CM: on}})
	require.ErrorIs(t, edge.Start(t.Context()), cm.ErrNoZone)
	keeper, _, _ := makeNode(t, mn, Config{Services: []string{service.Stats, service.Keyring, service.CM}, Sections: map[string]any{service.CM: on}})
	require.ErrorIs(t, keeper.Start(t.Context()), cm.ErrNoZone)

	cfg := Config{Services: []string{service.Manifests, service.Stats, service.Keyring, service.Gateway, service.DNS, service.CM}, Sections: map[string]any{service.CM: on}, CloudFqdn: "tau.example.io"}
	n, _, _ := makeNode(t, mn, cfg)
	require.NoError(t, n.Start(t.Context()))
	require.NotNil(t, n.TLSConfig(), "the node serves its gateway's names with the cloud's certificates")
	require.Equal(t, n.ID(), cm.On(&added{node: n}).Members()[0], "a cm node is its own first cm")

	on.Certificate.ACME.EAB.KeyID = "half"
	cfg.SetSection(service.CM, on)
	half, _, _ := makeNode(t, mn, cfg)
	require.ErrorContains(t, half.Start(t.Context()), "external account binding")
}

func accountKey(t *testing.T) string {
	t.Helper()
	_, blob, err := acme.MintKey()
	require.NoError(t, err)
	return string(blob)
}

// The node answers a public service's name, <name>.tau.<cloud>, with the cloud's
// certificate from its cm client, and has none to give when the cloud issues none
// (D108, D111).
func TestTheNodeAnswersAServicesNameWithTheCloudsCertificate(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{
		Services:  []string{service.Stats, service.PLM},
		Cloud:     "example.com",
		CloudFqdn: "tau.example.io",
		Sections:  map[string]any{service.CM: cm.Config{Certificate: cm.CertificateConfig{ACME: certificate.ACME{Enabled: true}}}},
	})
	require.NoError(t, n.Start(t.Context()))
	secure := n.TLSConfig()
	require.NotNil(t, secure)

	_, err := secure.GetCertificate(&tls.ClientHelloInfo{ServerName: "plm.tau.example.com"})
	require.Error(t, err, "no cm node keeps one, so nothing is presented")
	require.NotContains(t, err.Error(), "issues no certificate", "the name went to cm")
	_, err = secure.GetCertificate(&tls.ClientHelloInfo{ServerName: "elsewhere.example.com"})
	require.ErrorContains(t, err, "serves nothing at", "a name the node serves nothing at")

	// A CLOUD THAT ISSUES NOTHING has no certificate for its services' names.
	plain, _, _ := makeNode(t, mn, Config{Services: []string{service.Stats, service.PLM}, Cloud: "example.com"})
	require.NoError(t, plain.Start(t.Context()))
	_, err = plain.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: "plm.tau.example.com"})
	require.ErrorContains(t, err, "issues no certificate")
}
