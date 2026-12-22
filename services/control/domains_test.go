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

	got, err := h.domains.Claim(t.Context(), as(testToken, shop))
	require.NoError(t, err)
	require.Regexp(t, `^[0-9a-f]{8}\.shop\.example\.com$`, got.Msg.GetEntry(), "under a label of the project's own")
	require.Equal(t, "txt", got.Msg.GetType())
	require.Equal(t, cmmock.TokenOf(testProject, "shop.example.com"), got.Msg.GetToken())
	require.Equal(t, []string{testProject + " shop.example.com"}, d.Claims())

	d.Fail(errors.New("cm is down"))
	_, err = h.domains.Claim(t.Context(), as(testToken, shop))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "cm is down")
}

func TestOnlyAnAdminClaimsADomain(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Contributor)
	_, err := h.domains.Claim(t.Context(), as(testToken, shop))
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

	got, err := h.domains.Srv(t.Context(), as(testToken, prod))
	require.NoError(t, err)
	require.Equal(t, id, got.Msg.GetId())
	require.Equal(t, id+".srv.tau.example.io", got.Msg.GetFqdn())

	_, err = h.domains.Srv(t.Context(), as(testToken, &controlv1.ProxyRef{Project: testProject, Environment: "staging", Proxy: testProxy}))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a proxy cm gave no id")
	_, err = h.domains.Srv(t.Context(), as(testToken, &controlv1.ProxyRef{Project: testProject, Environment: "prod", Proxy: "pgwire"}))
	require.Equal(t, connect.CodeInvalidArgument, codeOf(err), "a proxy is named by its id")
	_, err = h.domains.Srv(t.Context(), as(strangerTok, prod))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a caller with no role")
	_, err = h.domains.Srv(t.Context(), as("", prod))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	require.Equal(t, []string{testProject + "/prod/" + testProxy}, d.Assigned(), "reading assigns nothing")
}

// A viewer reads the certificate a name of the deployment is served with: the
// project's own, from a zone it proved, or the wildcard of its generated domain.
// Another project's, the cloud's for a name outside the deployment's domain, and a
// name cm keeps none for are not found alike.
func TestAViewerReadsTheCertificatesADeploymentIsServedWith(t *testing.T) {
	h := newHarness(t, Config{})
	d := h.claiming(t)
	d.InZone("g.example.io")
	label := d.Assign(testProject, "prod", "")
	d.Issue("*."+label+".g.example.io", cmmock.Issued{Chain: []byte("generated chain")})
	d.Issue("*.other.g.example.io", cmmock.Issued{Chain: []byte("another deployment's")})
	d.Issue("shop.example.com", cmmock.Issued{Chain: []byte("shop chain"), Project: testProject, Zone: "example.com"})
	d.Issue("rival.example.com", cmmock.Issued{Chain: []byte("rival chain"), Project: "another-project", Zone: "example.com"})
	h.links.Grant(testProject, testUser, authclient.Viewer)
	ref := func(environment, name string) *controlv1.CertificateRef {
		return &controlv1.CertificateRef{Project: testProject, Environment: environment, Name: name}
	}

	got, err := h.domains.Certificate(t.Context(), as(testToken, ref("prod", "API."+label+".g.example.io.")))
	require.NoError(t, err)
	require.Equal(t, "*."+label+".g.example.io", got.Msg.GetName())
	require.Equal(t, []byte("generated chain"), got.Msg.GetChain())

	got, err = h.domains.Certificate(t.Context(), as(testToken, ref("staging", "shop.example.com")))
	require.NoError(t, err)
	require.Equal(t, "shop.example.com", got.Msg.GetName())
	require.Equal(t, []byte("shop chain"), got.Msg.GetChain())

	for _, other := range []*controlv1.CertificateRef{
		ref("prod", "api.other.g.example.io"),
		ref("staging", "api."+label+".g.example.io"),
		ref("prod", "rival.example.com"),
		ref("prod", "never.example.com"),
		ref("prod", ""),
	} {
		_, err := h.domains.Certificate(t.Context(), as(testToken, other))
		require.Equal(t, connect.CodeNotFound, codeOf(err), "%s in %s", other.GetName(), other.GetEnvironment())
	}
	_, err = h.domains.Certificate(t.Context(), as(strangerTok, ref("prod", "shop.example.com")))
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

	got, err := h.domains.Generated(t.Context(), as(testToken, prod))
	require.NoError(t, err)
	require.Equal(t, label, got.Msg.GetLabel())
	require.Equal(t, label+".g.example.io", got.Msg.GetFqdn())

	_, err = h.domains.Generated(t.Context(), as(testToken, &controlv1.Scope{Project: testProject, Environment: "staging"}))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a deployment cm gave no domain")
	_, err = h.domains.Generated(t.Context(), as(strangerTok, prod))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "a caller with no role")
	_, err = h.domains.Generated(t.Context(), as("", prod))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))
	require.Equal(t, []string{testProject + "/prod"}, d.Assigned(), "reading assigns nothing")

	d.Fail(errors.New("cm is down"))
	_, err = h.domains.Generated(t.Context(), as(testToken, prod))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
	require.NotContains(t, err.Error(), "cm is down")
}
