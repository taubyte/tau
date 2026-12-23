package boot

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"testing"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/instance"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/gateway"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// fixtureWithHosts is the vocabulary's project and the names it answers on
// under the cloud's zone, and the last of its generated gateway names.
func fixtureWithHosts(t *testing.T, cloud string) ([]byte, []string, string) {
	t.Helper()
	c, err := schema.New(schema.WithLocal("../../pkg/tcc/taubyte/v2/fixtures/basic"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	compiled, err := specs.Encode(mapped)
	require.NoError(t, err)

	p, err := specs.Load(compiled)
	require.NoError(t, err)
	at := specs.Place{Deployment: "k3x9q2mf", Cloud: cloud}
	var hosts []string
	var generated string
	for _, h := range p.Hosts() {
		hosts = append(hosts, h.In(at))
		if h.Generated && h.Kind == specs.KindGateway {
			generated = h.In(at)
		}
	}
	require.NotEmpty(t, generated)
	return compiled, hosts, generated
}

// A NODE WHOSE CLOUD ORDERS NO CERTIFICATE has none for a name it generated, since
// only cm certifies one: the handshake fails, answered with no certificate at all,
// and the clear listener still serves the name. acme_test.go has the node serve it
// over TLS once cm orders.
func TestANodeOrderingNoCertificateServesAGeneratedNameInTheClearOnly(t *testing.T) {
	const cloud = "tau.example.io"
	compiled, hosts, name := fixtureWithHosts(t, cloud)

	f := admit(t, File{
		Node: instance.Config{
			Services:  []string{service.Manifests, service.Gateway},
			CloudFqdn: cloud,
		},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTP:   "127.0.0.1:0",
		HTTPS:  "127.0.0.1:0",
	})
	handed := dream.Shipped{}.Hand()
	running, err := Start(t.Context(), f, handed)
	require.NoError(t, err)
	defer running.Close()
	require.NotEmpty(t, running.Address(), "the clear listener is still bound")
	require.NotEmpty(t, running.SecureAddress())

	_, err = handed.Manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled, Hosts: hosts,
	})
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+running.Address()+"/", nil)
	require.NoError(t, err)
	req.Host = name
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	_, err = io.ReadAll(res.Body)
	require.NoError(t, err)
	require.NotEqual(t, http.StatusNotFound, res.StatusCode, "the gateway found its route for the name in the clear")

	// ANY CERTIFICATE WOULD DO for this client, so a failure says none was offered.
	_, err = tls.Dial("tcp", running.SecureAddress(), &tls.Config{InsecureSkipVerify: true, ServerName: name})
	require.Error(t, err)
}

func TestTheHTTPSAddressIsInTheFile(t *testing.T) {
	out, err := yaml.Marshal(File{HTTPS: ":8443", Open: true})
	require.NoError(t, err)
	back, err := Read(write(t, string(out)))
	require.NoError(t, err)
	require.Equal(t, ":8443", back.HTTPS)
}

func TestAnHTTPSAddressAlreadyTakenIsAnError(t *testing.T) {
	first, err := Start(t.Context(), admit(t, File{
		Node:   instance.Config{Services: []string{service.Manifests, service.Gateway}},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTPS:  "127.0.0.1:0",
	}), dream.Shipped{}.Hand())
	require.NoError(t, err)
	defer first.Close()
	require.Empty(t, first.Address(), "no clear listener was asked for")

	_, err = Start(t.Context(), admit(t, File{
		Node:   instance.Config{Services: []string{service.Manifests, service.Gateway}},
		Root:   t.TempDir(),
		Listen: []string{"/ip4/127.0.0.1/tcp/0"},
		HTTPS:  first.SecureAddress(),
	}), dream.Shipped{}.Hand())
	require.ErrorContains(t, err, "listening on")
}

func TestATerminatingNodeTellsItsGatewayAndKeepsItsSection(t *testing.T) {
	var cfg instance.Config
	require.NoError(t, yaml.Unmarshal([]byte("gateway:\n  maxbody: 1024\n"), &cfg))

	told, err := servedOverTLS(cfg)
	require.NoError(t, err)
	var section gateway.Config
	require.NoError(t, told.Section(service.Gateway, &section))
	require.True(t, section.TLS)
	require.Equal(t, int64(1024), section.MaxBody, "what the operator wrote is kept")
	require.Equal(t, map[string]any{"maxbody": 1024}, cfg.Sections[service.Gateway], "and the file's own config is not changed")

	none, err := servedOverTLS(instance.Config{})
	require.NoError(t, err)
	var fresh gateway.Config
	require.NoError(t, none.Section(service.Gateway, &fresh))
	require.True(t, fresh.TLS, "a node whose file names no gateway section gets one")
}
