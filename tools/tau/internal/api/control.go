package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/pkg/proto/codec"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/control/v1/controlv1connect"
)

// control.go is control's calls: a project's secrets, what its environments run,
// and the claim proving a custom domain is its own. control answers a caller
// without the role as it answers a project that is not there.

func (c *Client) secrets() controlv1connect.SecretServiceClient {
	return controlv1connect.NewSecretServiceClient(c.authed, c.control.String(), codec.Option())
}

func (c *Client) deployments() controlv1connect.DeploymentServiceClient {
	return controlv1connect.NewDeploymentServiceClient(c.authed, c.control.String(), codec.Option())
}

func (c *Client) domains() controlv1connect.DomainServiceClient {
	return controlv1connect.NewDomainServiceClient(c.authed, c.control.String(), codec.Option())
}

// Secrets lists the names set in a project's environment. Values never come back:
// control has no call that reads one.
func (c *Client) Secrets(ctx context.Context, projectID, environment string) ([]string, error) {
	resp, err := c.secrets().List(ctx, connect.NewRequest(&controlv1.Scope{Project: projectID, Environment: environment}))
	if err != nil {
		return nil, refused(err)
	}
	return resp.Msg.GetNames(), nil
}

func (c *Client) SetSecret(ctx context.Context, projectID, environment, name string, value []byte) error {
	_, err := c.secrets().Set(ctx, connect.NewRequest(&controlv1.SetSecretRequest{
		Secret: &controlv1.Secret{Project: projectID, Environment: environment, Name: name},
		Value:  value,
	}))
	return refused(err)
}

func (c *Client) UnsetSecret(ctx context.Context, projectID, environment, name string) error {
	_, err := c.secrets().Unset(ctx, connect.NewRequest(&controlv1.Secret{Project: projectID, Environment: environment, Name: name}))
	return refused(err)
}

// Deployments are the environments a project has published.
func (c *Client) Deployments(ctx context.Context, projectID string) ([]string, error) {
	resp, err := c.deployments().List(ctx, connect.NewRequest(&controlv1.ProjectRequest{Project: projectID}))
	if err != nil {
		return nil, refused(err)
	}
	return resp.Msg.GetEnvironments(), nil
}

// Published is the compiled object a deployment runs.
func (c *Client) Published(ctx context.Context, projectID, environment string) ([]byte, error) {
	resp, err := c.deployments().Get(ctx, connect.NewRequest(&controlv1.Scope{Project: projectID, Environment: environment}))
	if err != nil {
		return nil, refused(err)
	}
	return resp.Msg.GetCompiled(), nil
}

// DomainClaim is the TXT record that proves a custom domain is a project's.
type DomainClaim struct {
	Entry string `json:"entry"`
	Type  string `json:"type"`
	Token string `json:"token"`
}

// ClaimDomain is the record to set for fqdn; the project's admins only.
func (c *Client) ClaimDomain(ctx context.Context, projectID, fqdn string) (*DomainClaim, error) {
	resp, err := c.domains().Claim(ctx, connect.NewRequest(&controlv1.ClaimRequest{Project: projectID, Fqdn: fqdn}))
	if err != nil {
		return nil, refused(err)
	}
	return &DomainClaim{Entry: resp.Msg.GetEntry(), Type: resp.Msg.GetType(), Token: resp.Msg.GetToken()}, nil
}

// GeneratedDomain is the domain the cloud gave a deployment on its first deploy,
// which its generated names sit under.
type GeneratedDomain struct {
	Label string `json:"label"`
	Fqdn  string `json:"fqdn"`
}

// Generated is a deployment's generated domain; its project's viewers and up.
func (c *Client) Generated(ctx context.Context, projectID, environment string) (*GeneratedDomain, error) {
	resp, err := c.domains().Generated(ctx, connect.NewRequest(&controlv1.Scope{Project: projectID, Environment: environment}))
	if err != nil {
		return nil, refused(err)
	}
	return &GeneratedDomain{Label: resp.Msg.GetLabel(), Fqdn: resp.Msg.GetFqdn()}, nil
}

// SrvName is where the cloud answers a proxy's port: its SRV id under srv in the
// cloud's services zone.
type SrvName struct {
	ID   string `json:"id"`
	Fqdn string `json:"fqdn"`
}

// Srv is the SRV name the cloud gave a deployment's proxy, by its resource id; its
// project's viewers and up.
func (c *Client) Srv(ctx context.Context, projectID, environment, proxyID string) (*SrvName, error) {
	resp, err := c.domains().Srv(ctx, connect.NewRequest(&controlv1.ProxyRef{Project: projectID, Environment: environment, Proxy: proxyID}))
	if err != nil {
		return nil, refused(err)
	}
	return &SrvName{ID: resp.Msg.GetId(), Fqdn: resp.Msg.GetFqdn()}, nil
}

// Refusal is a call control refused, said the way the CLI says a refusal. A
// control that never answered is no refusal: that error is connect's own.
type Refusal struct{ cause *connect.Error }

func (r *Refusal) Error() string {
	switch r.cause.Code() {
	case connect.CodeUnauthenticated:
		return unauthorizedText
	case connect.CodeNotFound:
		return notYoursText
	}
	return "the cloud refused: " + r.cause.Message()
}

func (r *Refusal) Unwrap() error { return r.cause }

func refused(err error) error {
	var c *connect.Error
	if errors.As(err, &c) && connect.IsWireError(c) {
		return &Refusal{cause: c}
	}
	return err
}
