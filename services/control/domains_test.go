package control

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
)

var shop = &controlv1.ClaimRequest{Project: testProject, Fqdn: "shop.example.com"}

func TestAnAdminGetsTheTXTRecordToSet(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Admin)

	// A claim whose answer the network lost is sent again and signed again, so how
	// many cm signed is one claim's only on a run the network carried intact.
	for {
		before, signed := h.faults(), len(d.Claims())
		got, err := sent(t, h.domains.Claim, testToken, shop)
		require.NoError(t, err)
		require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, got.Msg.GetEntry(), "under a label of the project's own")
		require.Equal(t, "txt", got.Msg.GetType())
		require.Equal(t, cmmock.TokenOf(testProject, "shop.example.com"), got.Msg.GetToken())
		claims := d.Claims()[signed:]
		if h.faults() == before {
			require.Equal(t, []string{testProject + " shop.example.com"}, claims)
			break
		}
		for _, c := range claims {
			require.Equal(t, testProject+" shop.example.com", c)
		}
	}

	d.Fail(errors.New("cm is down"))
	_, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "cm is down")
}

func TestOnlyAnAdminClaimsADomain(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Contributor)
	_, err := sent(t, h.domains.Claim, testToken, shop)
	require.Equal(t, connect.CodeNotFound, codeOf(err))
	require.Empty(t, d.Claims())

	_, err = h.domains.Claim(t.Context(), as("", shop))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
}

// NO CM ON THE NETWORK is no claim, and out of reach.
func TestCMOutOfReachIsUnavailable(t *testing.T) {
	h := newHarness(t, Config{})
	_, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	_, err = h.domains.Generated(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "prod"}))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	_, err = h.domains.Srv(t.Context(), as(testToken, &controlv1.ProxyRef{Project: testProject, Environment: "prod", Proxy: testProxy}))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	h.publishing(t, map[string]string{testProject + "/prod": shopCompiled(t, false)})
	_, err = h.domains.Certificate(t.Context(), as(testToken, &controlv1.CertificateRef{Project: testProject, Environment: "prod", Name: "shop.example.com"}))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}

// testProxy is a proxy resource of testProject.
const testProxy = "93045188-aa64-809f-839d-cfa4d8aa77bb"

// A viewer reads the SRV name cm gave a proxy; one cm gave none, a resource that is
// no proxy id, or a project the caller holds no role on, is refused as cm or the
// door refuses it.
func TestAViewerReadsAProxysSrvName(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	d.UnderServices("tau.example.io")
	id := d.AssignSrv(testProject, "prod", "", testProxy)
	h.links.Grant(testProject, testUser, authclient.Viewer)
	prod := &controlv1.ProxyRef{Project: testProject, Environment: "prod", Proxy: testProxy}

	got, err := sent(t, h.domains.Srv, testToken, prod)
	require.NoError(t, err)
	require.Equal(t, id, got.Msg.GetId())
	require.Equal(t, id+".srv.tau.example.io", got.Msg.GetFqdn())

	_, err = sent(t, h.domains.Srv, testToken, &controlv1.ProxyRef{Project: testProject, Environment: "staging", Proxy: testProxy})
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a proxy cm gave no id")
	_, err = sent(t, h.domains.Srv, testToken, &controlv1.ProxyRef{Project: testProject, Environment: "prod", Proxy: "pgwire"})
	require.Equal(t, connect.CodeInvalidArgument, codeOf(err), "a proxy is named by its id")
	_, err = sent(t, h.domains.Srv, strangerTok, prod)
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a caller with no role")
	_, err = h.domains.Srv(t.Context(), as("", prod))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	require.Equal(t, []string{testProject + "/prod/" + testProxy}, d.Assigned(), "reading assigns nothing")
}

// A viewer reads the certificate a name of the deployment is served with: the
// project's own certificate covering it, from the source the environment declares,
// or the wildcard of its generated domain. The cloud's for a name outside the
// deployment's domain, a name no certificate covers, an environment never
// published, and a certificate cm holds nothing for are not found alike.
func TestAViewerReadsTheCertificatesADeploymentIsServedWith(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{
		testProject + "/prod":    shopCompiled(t, false),
		testProject + "/staging": shopCompiled(t, true),
		otherProject + "/prod":   shopCompiled(t, false),
	})
	d := h.claiming(t)
	d.InZone("g.example.io")
	label := d.Assign(testProject, "prod", "")
	d.Issue("*."+label+".g.example.io", cmmock.Issued{Chain: []byte("generated chain")})
	d.Issue("*.other.g.example.io", cmmock.Issued{Chain: []byte("another deployment's")})
	d.Hold(testProject, exampleCertificate, cmmock.Issued{Chain: []byte("ordered chain")})
	d.Hold(testProject, exampleCertificate, cmmock.Issued{Chain: []byte("uploaded chain"), Provided: true})
	d.Hold(otherProject, exampleCertificate, cmmock.Issued{Chain: []byte("rival chain")})
	h.links.Grant(testProject, testUser, authclient.Viewer)
	ref := func(environment, name string) *controlv1.CertificateRef {
		return &controlv1.CertificateRef{Project: testProject, Environment: environment, Name: name}
	}

	got, err := sent(t, h.domains.Certificate, testToken, ref("prod", "API."+label+".g.example.io."))
	require.NoError(t, err)
	require.Equal(t, "*."+label+".g.example.io", got.Msg.GetName())
	require.Equal(t, []byte("generated chain"), got.Msg.GetChain())

	got, err = sent(t, h.domains.Certificate, testToken, ref("prod", "Shop.Example.com"))
	require.NoError(t, err)
	require.Equal(t, exampleCertificate, got.Msg.GetCertificate())
	require.Empty(t, got.Msg.GetName())
	require.Equal(t, []byte("ordered chain"), got.Msg.GetChain(), "prod orders it")

	got, err = sent(t, h.domains.Certificate, testToken, ref("staging", "shop.example.com"))
	require.NoError(t, err)
	require.Equal(t, []byte("uploaded chain"), got.Msg.GetChain(), "staging provides it")

	for _, other := range []*controlv1.CertificateRef{
		ref("prod", "api.other.g.example.io"),
		ref("staging", "api."+label+".g.example.io"),
		ref("prod", "shop.example.org"),
		ref("dev", "shop.example.com"),
		ref("prod", ""),
	} {
		_, err := sent(t, h.domains.Certificate, testToken, other)
		require.Equal(t, connect.CodeNotFound, codeOf(err), "%s in %s", other.GetName(), other.GetEnvironment())
	}
	_, err = sent(t, h.domains.Certificate, strangerTok, ref("prod", "shop.example.com"))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a caller with no role")
	_, err = h.domains.Certificate(t.Context(), as("", ref("prod", "shop.example.com")))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
}

// A viewer reads the domain cm gave a deployment; one cm gave none, or a project
// the caller holds no role on, is not found alike.
func TestAViewerReadsADeploymentsGeneratedDomain(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	d.InZone("g.example.io")
	label := d.Assign(testProject, "prod", "")
	h.links.Grant(testProject, testUser, authclient.Viewer)
	prod := &controlv1.Scope{Project: testProject, Environment: "prod"}

	got, err := sent(t, h.domains.Generated, testToken, prod)
	require.NoError(t, err)
	require.Equal(t, label, got.Msg.GetLabel())
	require.Equal(t, label+".g.example.io", got.Msg.GetFqdn())

	_, err = sent(t, h.domains.Generated, testToken, &controlv1.Scope{Project: testProject, Environment: "staging"})
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a deployment cm gave no domain")
	_, err = sent(t, h.domains.Generated, strangerTok, prod)
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a caller with no role")
	_, err = h.domains.Generated(t.Context(), as("", prod))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	require.Equal(t, []string{testProject + "/prod"}, d.Assigned(), "reading assigns nothing")

	d.Fail(errors.New("cm is down"))
	_, err = h.domains.Generated(t.Context(), as(testToken, prod))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "cm is down")
}
