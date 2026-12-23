package cli

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"connectrpc.com/connect"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
)

// control as the CLI reaches it, over fakeBuild's state: the secrets it keeps, what
// it published and the claims it signs, refusing any token but a valid one and
// answering a project it does not know as not found, the way control does.

type controlSecrets struct{ f *fakeBuild }

type controlDeployments struct{ f *fakeBuild }

type controlDomains struct{ f *fakeBuild }

func (f *fakeBuild) admitControl(h http.Header, procedure string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "POST "+procedure)
	f.mu.Unlock()
	if tok, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer "); !ok || !f.auth.valid(tok) {
		return connect.NewError(connect.CodeUnauthenticated, errors.New("unauthorized"))
	}
	return nil
}

func notFound() error { return connect.NewError(connect.CodeNotFound, errors.New("not found")) }

func scopeKey(project, environment string) string { return project + "/" + environment }

func (c controlSecrets) List(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.SecretNames], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	var names []string
	for name := range c.f.secrets[scopeKey(req.Msg.GetProject(), req.Msg.GetEnvironment())] {
		names = append(names, name)
	}
	return connect.NewResponse(&controlv1.SecretNames{Names: names}), nil
}

func (c controlSecrets) Set(_ context.Context, req *connect.Request[controlv1.SetSecretRequest]) (*connect.Response[controlv1.SetSecretResponse], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	at := req.Msg.GetSecret()
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.failSecrets {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("a service this call needs is out of reach"))
	}
	key := scopeKey(at.GetProject(), at.GetEnvironment())
	if c.f.secrets[key] == nil {
		c.f.secrets[key] = map[string][]byte{}
	}
	c.f.secrets[key][at.GetName()] = req.Msg.GetValue()
	return connect.NewResponse(&controlv1.SetSecretResponse{}), nil
}

func (c controlSecrets) Unset(_ context.Context, req *connect.Request[controlv1.Secret]) (*connect.Response[controlv1.UnsetSecretResponse], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	delete(c.f.secrets[scopeKey(req.Msg.GetProject(), req.Msg.GetEnvironment())], req.Msg.GetName())
	return connect.NewResponse(&controlv1.UnsetSecretResponse{}), nil
}

func (c controlDeployments) List(_ context.Context, req *connect.Request[controlv1.ProjectRequest]) (*connect.Response[controlv1.Environments], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	var environments []string
	for key := range c.f.published {
		if environment, ok := strings.CutPrefix(key, req.Msg.GetProject()+"/"); ok {
			environments = append(environments, environment)
		}
	}
	if len(environments) == 0 {
		return nil, notFound()
	}
	sort.Strings(environments)
	return connect.NewResponse(&controlv1.Environments{Environments: environments}), nil
}

func (c controlDeployments) Get(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.Deployment], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	c.f.mu.Lock()
	compiled, ok := c.f.published[scopeKey(req.Msg.GetProject(), req.Msg.GetEnvironment())]
	c.f.mu.Unlock()
	if !ok {
		return nil, notFound()
	}
	return connect.NewResponse(&controlv1.Deployment{Compiled: compiled}), nil
}

func (c controlDomains) Claim(_ context.Context, req *connect.Request[controlv1.ClaimRequest]) (*connect.Response[controlv1.DomainClaim], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	if req.Msg.GetProject() != "proj-1" {
		return nil, notFound()
	}
	return connect.NewResponse(&controlv1.DomainClaim{Entry: "proj-1xx." + req.Msg.GetFqdn(), Type: "txt", Token: "signed"}), nil
}

// Generated is proj-1's prod domain; every other deployment was given none.
func (c controlDomains) Generated(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.GeneratedDomain], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	if req.Msg.GetProject() != "proj-1" || req.Msg.GetEnvironment() != "prod" {
		return nil, notFound()
	}
	return connect.NewResponse(&controlv1.GeneratedDomain{Label: "k3x9q2mf", Fqdn: "k3x9q2mf.g.example.io"}), nil
}

// Srv is the SRV name of proj-1's prod proxy testProxyID; every other proxy was given
// none.
func (c controlDomains) Srv(_ context.Context, req *connect.Request[controlv1.ProxyRef]) (*connect.Response[controlv1.SrvName], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	if req.Msg.GetProject() != "proj-1" || req.Msg.GetEnvironment() != "prod" || req.Msg.GetProxy() != testProxyID {
		return nil, notFound()
	}
	return connect.NewResponse(&controlv1.SrvName{Id: "s7v2k4qa", Fqdn: "s7v2k4qa.srv.tau.example.io"}), nil
}

// Certificate is the wildcard of proj-1's prod domain, for a name under it, and
// testCertificateID for api.example.com; every other name has none.
func (c controlDomains) Certificate(_ context.Context, req *connect.Request[controlv1.CertificateRef]) (*connect.Response[controlv1.KeptCertificate], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	if req.Msg.GetProject() == "proj-1" && req.Msg.GetEnvironment() == "prod" && req.Msg.GetName() == "api.example.com" {
		return connect.NewResponse(&controlv1.KeptCertificate{
			Certificate: testCertificateID, Names: []string{"*.example.com", "example.com"}, Chain: []byte(testChain), NotAfter: 1800000000, KeptAt: 1790000000,
		}), nil
	}
	if req.Msg.GetProject() != "proj-1" || req.Msg.GetEnvironment() != "prod" || !strings.HasSuffix(req.Msg.GetName(), ".k3x9q2mf.g.example.io") {
		return nil, notFound()
	}
	return connect.NewResponse(&controlv1.KeptCertificate{Name: "*.k3x9q2mf.g.example.io", Chain: []byte(testChain), NotAfter: 1800000000, KeptAt: 1790000000}), nil
}

type controlCertificates struct{ f *fakeBuild }

// Upload keeps proj-1's testCertificateID when its chain is testChain, and refuses any
// other as one that does not fit, the way control does.
func (c controlCertificates) Upload(_ context.Context, req *connect.Request[controlv1.UploadCertificateRequest]) (*connect.Response[controlv1.KeptCertificate], error) {
	if err := c.f.admitControl(req.Header(), req.Spec().Procedure); err != nil {
		return nil, err
	}
	if req.Msg.GetProject() != "proj-1" || req.Msg.GetCertificate() != testCertificateID {
		return nil, notFound()
	}
	if string(req.Msg.GetChain()) != testChain {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cm: the certificate does not fit: it does not cover api.example.com"))
	}
	c.f.mu.Lock()
	c.f.certificateKey = req.Msg.GetKey()
	c.f.mu.Unlock()
	return connect.NewResponse(&controlv1.KeptCertificate{
		Certificate: testCertificateID, Names: []string{"*.example.com", "example.com"},
		Chain: req.Msg.GetChain(), NotAfter: 1800000000, KeptAt: 1790000000,
	}), nil
}

const (
	testProxyID       = "93045188-aa64-809f-839d-cfa4d8aa77bb"
	testCertificateID = "acf7165f-ade1-4fc1-b70e-917c900b3cb8"
	testChain         = "-----BEGIN CERTIFICATE-----\nleaf\n-----END CERTIFICATE-----\n"
)
