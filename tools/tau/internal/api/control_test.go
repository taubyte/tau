package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/proto/codec"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
)

// fakeControl is control holding one project's secrets and deployments, refusing
// every call with refuse when it is set.
type fakeControl struct {
	secrets  map[string][]byte
	deployed map[string][]byte
	tokens   []string
	refuse   *connect.Error
}

func (f *fakeControl) admit(h http.Header) error {
	f.tokens = append(f.tokens, h.Get("Authorization"))
	if f.refuse != nil {
		return f.refuse
	}
	return nil
}

func (f *fakeControl) List(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.SecretNames], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	var names []string
	for name := range f.secrets {
		names = append(names, name)
	}
	return connect.NewResponse(&controlv1.SecretNames{Names: names}), nil
}

func (f *fakeControl) Set(_ context.Context, req *connect.Request[controlv1.SetSecretRequest]) (*connect.Response[controlv1.SetSecretResponse], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	f.secrets[req.Msg.GetSecret().GetName()] = req.Msg.GetValue()
	return connect.NewResponse(&controlv1.SetSecretResponse{}), nil
}

func (f *fakeControl) Unset(_ context.Context, req *connect.Request[controlv1.Secret]) (*connect.Response[controlv1.UnsetSecretResponse], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	delete(f.secrets, req.Msg.GetName())
	return connect.NewResponse(&controlv1.UnsetSecretResponse{}), nil
}

// deployed is the fake's deployments, a service of their own.
type deployed struct{ *fakeControl }

func (d deployed) List(_ context.Context, req *connect.Request[controlv1.ProjectRequest]) (*connect.Response[controlv1.Environments], error) {
	if err := d.admit(req.Header()); err != nil {
		return nil, err
	}
	var environments []string
	for environment := range d.deployed {
		environments = append(environments, environment)
	}
	return connect.NewResponse(&controlv1.Environments{Environments: environments}), nil
}

func (d deployed) Get(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.Deployment], error) {
	if err := d.admit(req.Header()); err != nil {
		return nil, err
	}
	compiled, ok := d.deployed[req.Msg.GetEnvironment()]
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("not found"))
	}
	return connect.NewResponse(&controlv1.Deployment{Compiled: compiled}), nil
}

func (f *fakeControl) Claim(_ context.Context, req *connect.Request[controlv1.ClaimRequest]) (*connect.Response[controlv1.DomainClaim], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&controlv1.DomainClaim{Entry: "0123abcd." + req.Msg.GetFqdn(), Type: "txt", Token: "proof-of-" + req.Msg.GetProject()}), nil
}

// Generated is every deployed environment's domain, one label under g.example.io.
func (f *fakeControl) Generated(_ context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.GeneratedDomain], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	if _, ok := f.deployed[req.Msg.GetEnvironment()]; !ok {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("not found"))
	}
	return connect.NewResponse(&controlv1.GeneratedDomain{Label: "k3x9q2mf", Fqdn: "k3x9q2mf.g.example.io"}), nil
}

// Srv is the one proxy of every deployed environment, s7v2k4qa under srv.tau.example.io.
func (f *fakeControl) Srv(_ context.Context, req *connect.Request[controlv1.ProxyRef]) (*connect.Response[controlv1.SrvName], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	if _, ok := f.deployed[req.Msg.GetEnvironment()]; !ok || req.Msg.GetProxy() != fakeProxy {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("not found"))
	}
	return connect.NewResponse(&controlv1.SrvName{Id: "s7v2k4qa", Fqdn: "s7v2k4qa.srv.tau.example.io"}), nil
}

// Certificate is the wildcard of every deployed environment's generated domain.
func (f *fakeControl) Certificate(_ context.Context, req *connect.Request[controlv1.CertificateRef]) (*connect.Response[controlv1.KeptCertificate], error) {
	if err := f.admit(req.Header()); err != nil {
		return nil, err
	}
	if _, ok := f.deployed[req.Msg.GetEnvironment()]; !ok || !strings.HasSuffix(req.Msg.GetName(), ".k3x9q2mf.g.example.io") {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("not found"))
	}
	return connect.NewResponse(&controlv1.KeptCertificate{Name: "*.k3x9q2mf.g.example.io", Chain: []byte("chain"), NotAfter: 1800000000, KeptAt: 1790000000}), nil
}

// fakeProxy is the one proxy the fake's deployments hold.
const fakeProxy = "93045188-aa64-809f-839d-cfa4d8aa77bb"

func controlled(t *testing.T) (*Client, *fakeControl) {
	t.Helper()
	f := &fakeControl{secrets: map[string][]byte{}, deployed: map[string][]byte{"prod": []byte("compiled")}}
	mux := http.NewServeMux()
	mux.Handle(controlv1connect.NewSecretServiceHandler(f, codec.Option()))
	mux.Handle(controlv1connect.NewDeploymentServiceHandler(deployed{f}, codec.Option()))
	mux.Handle(controlv1connect.NewDomainServiceHandler(f, codec.Option()))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c, err := New(Doors{Auth: "http://auth.invalid", PLM: "http://plm.invalid", Control: srv.URL}, Static("tok"), srv.Client())
	require.NoError(t, err)
	return c, f
}

func TestSecretsRoundTripThroughControl(t *testing.T) {
	c, f := controlled(t)
	require.NoError(t, c.SetSecret(t.Context(), "p", "prod", "A", []byte("v")))
	require.Equal(t, []byte("v"), f.secrets["A"])
	names, err := c.Secrets(t.Context(), "p", "prod")
	require.NoError(t, err)
	require.Equal(t, []string{"A"}, names)
	require.NoError(t, c.UnsetSecret(t.Context(), "p", "prod", "A"))
	require.Empty(t, f.secrets)
	require.Equal(t, []string{"Bearer tok", "Bearer tok", "Bearer tok"}, f.tokens, "every call carries the tau token")
}

func TestDeploymentsAreReadFromControl(t *testing.T) {
	c, _ := controlled(t)
	environments, err := c.Deployments(t.Context(), "p")
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, environments)
	compiled, err := c.Published(t.Context(), "p", "prod")
	require.NoError(t, err)
	require.Equal(t, []byte("compiled"), compiled)

	_, err = c.Published(t.Context(), "p", "preview")
	require.EqualError(t, err, notYoursText)
}

func TestADomainIsClaimedThroughControl(t *testing.T) {
	c, _ := controlled(t)
	claim, err := c.ClaimDomain(t.Context(), "p", "shop.example.com")
	require.NoError(t, err)
	require.Equal(t, &DomainClaim{Entry: "0123abcd.shop.example.com", Type: "txt", Token: "proof-of-p"}, claim)
}

func TestAGeneratedDomainIsReadThroughControl(t *testing.T) {
	c, _ := controlled(t)
	got, err := c.Generated(t.Context(), "p", "prod")
	require.NoError(t, err)
	require.Equal(t, &GeneratedDomain{Label: "k3x9q2mf", Fqdn: "k3x9q2mf.g.example.io"}, got)
	_, err = c.Generated(t.Context(), "p", "preview")
	require.EqualError(t, err, notYoursText)
}

func TestAProxysSrvNameIsReadThroughControl(t *testing.T) {
	c, _ := controlled(t)
	got, err := c.Srv(t.Context(), "p", "prod", fakeProxy)
	require.NoError(t, err)
	require.Equal(t, &SrvName{ID: "s7v2k4qa", Fqdn: "s7v2k4qa.srv.tau.example.io"}, got)
	_, err = c.Srv(t.Context(), "p", "preview", fakeProxy)
	require.EqualError(t, err, notYoursText)
}

func TestACertificateIsReadThroughControl(t *testing.T) {
	c, _ := controlled(t)
	got, err := c.Certificate(t.Context(), "p", "prod", "api.k3x9q2mf.g.example.io")
	require.NoError(t, err)
	require.Equal(t, &Certificate{Name: "*.k3x9q2mf.g.example.io", Chain: "chain", NotAfter: time.Unix(1800000000, 0).UTC(), KeptAt: time.Unix(1790000000, 0).UTC()}, got)
	_, err = c.Certificate(t.Context(), "p", "preview", "api.k3x9q2mf.g.example.io")
	require.EqualError(t, err, notYoursText)
}

// A refusal is said as the CLI says it, and still carries control's code.
func TestControlsRefusalsAreSaidPlainly(t *testing.T) {
	c, f := controlled(t)
	for code, said := range map[connect.Code]string{
		connect.CodeUnauthenticated: unauthorizedText,
		connect.CodeNotFound:        notYoursText,
		connect.CodeUnavailable:     "the cloud refused: a service this call needs is out of reach",
	} {
		f.refuse = connect.NewError(code, errors.New("a service this call needs is out of reach"))
		calls := []error{
			c.SetSecret(t.Context(), "p", "prod", "A", nil),
			c.UnsetSecret(t.Context(), "p", "prod", "A"),
		}
		_, err := c.Secrets(t.Context(), "p", "prod")
		calls = append(calls, err)
		_, err = c.Deployments(t.Context(), "p")
		calls = append(calls, err)
		_, err = c.Published(t.Context(), "p", "prod")
		calls = append(calls, err)
		_, err = c.ClaimDomain(t.Context(), "p", "shop.example.com")
		calls = append(calls, err)
		_, err = c.Generated(t.Context(), "p", "prod")
		calls = append(calls, err)
		_, err = c.Srv(t.Context(), "p", "prod", fakeProxy)
		calls = append(calls, err)
		for _, err := range calls {
			require.EqualError(t, err, said)
			require.Equal(t, code, connect.CodeOf(err))
		}
	}
}

func TestAControlNobodyAnswersIsNoRefusal(t *testing.T) {
	c, err := New(Doors{Auth: "http://127.0.0.1:1", PLM: "http://127.0.0.1:1", Control: "http://127.0.0.1:1"}, Static("tok"), nil)
	require.NoError(t, err)
	_, err = c.Secrets(t.Context(), "p", "prod")
	var refusal *Refusal
	require.False(t, errors.As(err, &refusal), "nothing answered, so nothing refused")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

	require.ErrorIs(t, refused(context.Canceled), context.Canceled, "an error that is no connect error passes as it is")
	require.NoError(t, refused(nil))
}
