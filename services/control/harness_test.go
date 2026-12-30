package control

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	authclient "github.com/taubyte/tau/services/auth/client"
	authmock "github.com/taubyte/tau/services/auth/mock"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	vault "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/vault/vaulttest"
)

// The fixture is control started on an instance that reaches auth over the network,
// as control does, and the vault, manifests and cm started on the network by the
// tests that reach them. A test calls control's door through its generated clients.

const (
	testProject  = "01a1e69d-9222-7cb7-aec1-eadfffd7ac13"
	otherProject = "01a1e69d-9222-7cb7-aec1-eadfffd7ac14"
	testToken    = "tau_token"
	testUser     = "user-1"
	strangerTok  = "tok-mallory"
)

type harness struct {
	links *authmock.Links
	mn    *peer.Mocknet
	in    *servicetest.Instance
	nodes []*servicetest.Instance
	srv   service.Service

	secrets      controlv1connect.SecretServiceClient
	deployments  controlv1connect.DeploymentServiceClient
	domains      controlv1connect.DomainServiceClient
	certificates controlv1connect.CertificateServiceClient
	url          string
}

// newHarness is control, configured with cfg, on a network whose auth grants
// testUser, whose token is testToken, the owner role on testProject, and knows
// mallory, who holds no role.
func newHarness(t *testing.T, cfg Config) *harness {
	t.Helper()
	return harnessOn(t, peertest.Net(t), cfg)
}

// harnessOn is newHarness on fresh nodes of mn. A run the network faulted is run
// again here: the faults a network plans follow its seed and its nodes, so the same
// run on a new network of the same seed meets the same faults.
func harnessOn(t *testing.T, mn *peer.Mocknet, cfg Config) *harness {
	t.Helper()
	links := authmock.NewLinks()
	links.Grant(testProject, testUser, authclient.Owner)
	ids := authmock.NewIdentities()
	ids.Issue(testToken, testUser)
	ids.Issue(strangerTok, "mallory")
	a := servicetest.New(t, mn)
	a.Start(t, service.Auth, links.On(a.For(t, service.Auth)).Verifying(ids))
	h := started(t, mn, cfg, a)
	h.links = links
	h.found(t, authclient.Protocol)
	return h
}

// started is control on an instance of mn beside others.
func started(t *testing.T, mn *peer.Mocknet, cfg Config, others ...*servicetest.Instance) *harness {
	t.Helper()
	in := servicetest.New(t, mn, others...)
	in.Configure(Descriptor.Name, configured(cfg))
	s, err := New(in.For(t, Descriptor.Name))
	require.NoError(t, err)
	in.Start(t, Descriptor.Name, s)

	srv := httptest.NewServer(s.(service.Public).Public())
	t.Cleanup(srv.Close)
	return &harness{
		mn:           mn,
		in:           in,
		nodes:        append(others, in),
		srv:          s,
		secrets:      controlv1connect.NewSecretServiceClient(srv.Client(), srv.URL, codec.Option()),
		deployments:  controlv1connect.NewDeploymentServiceClient(srv.Client(), srv.URL, codec.Option()),
		domains:      controlv1connect.NewDomainServiceClient(srv.Client(), srv.URL, codec.Option()),
		certificates: controlv1connect.NewCertificateServiceClient(srv.Client(), srv.URL, codec.Option()),
		url:          srv.URL,
	}
}

// exampleCertificate is the basic fixture's certificate, for every name in its zone.
const exampleCertificate = "acf7165f-ade1-4fc1-b70e-917c900b3cb8"

// shopCompiled is the basic fixture as tcc compiles it, its certificate provided
// when provided says, ordered otherwise.
func shopCompiled(t *testing.T, provided bool) string {
	t.Helper()
	comp, err := schema.New(schema.WithLocal("../../pkg/tcc/taubyte/v2/fixtures/basic"), schema.WithBranch("main"), schema.WithProject(testProject))
	require.NoError(t, err)
	obj, _, err := comp.Compile(t.Context())
	require.NoError(t, err)
	c, err := specs.Map(obj)
	require.NoError(t, err)
	if provided {
		for _, cert := range c.GetObject().GetCertificate() {
			cert.Source = specs.CertificateSourceProvided
		}
	}
	b, err := specs.Encode(c)
	require.NoError(t, err)
	return string(b)
}

// configured is control's section, written as cfg.
func configured(cfg Config) func(into any) error {
	return func(into any) error {
		if c, ok := into.(*Config); ok {
			*c = cfg
		}
		return nil
	}
}

// faults is how many faults the network has made between control's node and the
// others. A step whose exact outcome needs every call of it carried intact reads it
// before and after.
func (h *harness) faults() uint64 {
	var n uint64
	for _, other := range h.nodes {
		if other != h.in {
			n += h.mn.Faulted(h.in.ID(), other.ID())
		}
	}
	return n
}

// instance is another instance on the harness's network.
func (h *harness) instance(t *testing.T) *servicetest.Instance {
	t.Helper()
	in := servicetest.New(t, h.mn, h.nodes...)
	h.nodes = append(h.nodes, in)
	return in
}

// found is once control's instance finds what serves id.
func (h *harness) found(t *testing.T, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool { return len(discovery.Find(h.in, id).Known()) > 0 }, 10*time.Second, 10*time.Millisecond, "discovery never found %s", id)
}

// vaulted is a vault on the network, found by control.
func (h *harness) vaulted(t *testing.T) *vaulttest.Vault {
	t.Helper()
	v := vaulttest.Serve(t, h.instance(t))
	h.found(t, vault.Protocol)
	return v
}

// publishing is manifests on the network, found by control, holding what each
// "project/environment" was published with.
func (h *harness) publishing(t *testing.T, deployments map[string]string) {
	t.Helper()
	r := manifeststest.Serve(t, h.instance(t))
	h.found(t, manifests.Protocol)
	for at, compiled := range deployments {
		project, environment, _ := strings.Cut(at, "/")
		r.Publish(t, manifests.Publication{Project: project, Environment: environment, Revision: 1, Compiled: []byte(compiled)})
	}
}

// claiming is cm on the network, found by control, signing domain claims.
func (h *harness) claiming(t *testing.T) *cmmock.CM {
	t.Helper()
	in := h.instance(t)
	c := cmmock.New(cm.Defaults())
	in.Start(t, service.CM, c.On(in.For(t, service.CM)))
	h.found(t, cm.Protocol)
	return c
}

// as is msg, sent with token as its bearer.
func as[T any](token string, msg *T) *connect.Request[T] {
	r := connect.NewRequest(msg)
	if token != "" {
		r.Header().Set("Authorization", bearerPrefix+token)
	}
	return r
}

// sent is msg sent to call with token as its bearer, and sent again while control
// answers Unavailable: a service the call needs was out of reach for now, and
// control's callers send it again.
func sent[Req, Res any](t *testing.T, call func(context.Context, *connect.Request[Req]) (*connect.Response[Res], error), token string, msg *Req) (*connect.Response[Res], error) {
	return rpctest.Again(t, func() (*connect.Response[Res], error) { return call(t.Context(), as(token, msg)) })
}

// codeOf is the code a call answered with, OK for none.
func codeOf(err error) connect.Code {
	if err == nil {
		return 0
	}
	return connect.CodeOf(err)
}

// preflight is a browser's preflight of a call from origin.
func (h *harness) preflight(t *testing.T, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, h.url+controlv1connect.SecretServiceListProcedure, nil)
	require.NoError(t, err)
	req.Header.Set("Origin", origin)
	req.Header.Set("Access-Control-Request-Method", http.MethodPost)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	return resp
}
