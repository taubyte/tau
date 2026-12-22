package control

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
)

// secrets writes a project's secrets to the vault: the one write not from a git
// push, since a value in git is the failure.
type secrets struct{ *door }

func (s secrets) List(ctx context.Context, req *connect.Request[controlv1.Scope]) (*connect.Response[controlv1.SecretNames], error) {
	at := req.Msg
	ctx, cancel := s.call(ctx)
	defer cancel()
	if err := s.admit(ctx, req.Header(), toKeepSecrets, at.GetProject(), at.GetEnvironment()); err != nil {
		return nil, err
	}
	names, err := s.reach.secrets.List(ctx, at.GetProject(), at.GetEnvironment())
	if err != nil {
		return nil, forwarded("listing secrets", err)
	}
	return connect.NewResponse(&controlv1.SecretNames{Names: names}), nil
}

func (s secrets) Set(ctx context.Context, req *connect.Request[controlv1.SetSecretRequest]) (*connect.Response[controlv1.SetSecretResponse], error) {
	at := req.Msg.GetSecret()
	if len(req.Msg.GetValue()) > maxSecretValue {
		return nil, connect.NewError(connect.CodeResourceExhausted, errors.New("the value is too large"))
	}
	ctx, cancel := s.call(ctx)
	defer cancel()
	if err := s.admit(ctx, req.Header(), toKeepSecrets, at.GetProject(), at.GetEnvironment(), at.GetName()); err != nil {
		return nil, err
	}
	if err := s.reach.secrets.Set(ctx, at.GetProject(), at.GetEnvironment(), at.GetName(), req.Msg.GetValue()); err != nil {
		return nil, forwarded("setting a secret", err)
	}
	return connect.NewResponse(&controlv1.SetSecretResponse{}), nil
}

func (s secrets) Unset(ctx context.Context, req *connect.Request[controlv1.Secret]) (*connect.Response[controlv1.UnsetSecretResponse], error) {
	at := req.Msg
	ctx, cancel := s.call(ctx)
	defer cancel()
	if err := s.admit(ctx, req.Header(), toKeepSecrets, at.GetProject(), at.GetEnvironment(), at.GetName()); err != nil {
		return nil, err
	}
	if err := s.reach.secrets.Delete(ctx, at.GetProject(), at.GetEnvironment(), at.GetName()); err != nil {
		return nil, forwarded("unsetting a secret", err)
	}
	return connect.NewResponse(&controlv1.UnsetSecretResponse{}), nil
}
