// Package vaulttest is a vault on the network for the tests of services that keep or
// read secrets, found by discovery as the vault is: one answering the secrets a test
// sets, or the vault itself.
package vaulttest

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1/vaultv1connect"
	vault "github.com/taubyte/tau/services/vault/client"
)

// Vault keeps the secrets a test or a client sets, and answers reads, lists and
// deletes of them as the vault does.
type Vault struct {
	vaultv1connect.UnimplementedVaultServiceHandler

	mu      sync.Mutex
	secrets map[secret]string
	asked   int
	err     error
}

// secret is where one secret is kept.
type secret struct{ project, environment, name string }

// Serve runs a vault on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) *Vault {
	t.Helper()
	v := &Vault{secrets: map[secret]string{}}
	mux := http.NewServeMux()
	mux.Handle(vaultv1connect.NewVaultServiceHandler(v, codec.Option()))
	srv, err := rpc.Listen(t.Context(), in.Host(), vault.Protocol, mux)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return v
}

// Hold is a secret the vault answers from now on.
func (v *Vault) Hold(project, environment, name, value string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.secrets[secret{project, environment, name}] = value
}

// Asked is how many reads the vault answered.
func (v *Vault) Asked() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.asked
}

func (v *Vault) Get(_ context.Context, req *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Secret], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked++
	value, ok := v.secrets[secret{req.Msg.GetProject(), req.Msg.GetEnvironment(), req.Msg.GetName()}]
	return connect.NewResponse(&vaultv1.Secret{Found: ok, Value: []byte(value)}), nil
}

// Fail answers every write, list and delete with err from now on, as a vault out of
// reach; a connect error crosses with its code. Nil answers again.
func (v *Vault) Fail(err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.err = err
}

// Held is every secret kept, by "project/environment/name".
func (v *Vault) Held() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := make(map[string]string, len(v.secrets))
	for at, value := range v.secrets {
		out[at.project+"/"+at.environment+"/"+at.name] = value
	}
	return out
}

// failing is the vault's answer when a test made it fail; v.mu held.
func (v *Vault) failing() error {
	if v.err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(v.err, &ce) {
		return ce
	}
	return connect.NewError(connect.CodeUnavailable, v.err)
}

func (v *Vault) Set(_ context.Context, req *connect.Request[vaultv1.SetRequest]) (*connect.Response[vaultv1.Empty], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.failing(); err != nil {
		return nil, err
	}
	ref := req.Msg.GetRef()
	v.secrets[secret{ref.GetProject(), ref.GetEnvironment(), ref.GetName()}] = string(req.Msg.GetValue())
	return connect.NewResponse(&vaultv1.Empty{}), nil
}

func (v *Vault) List(_ context.Context, req *connect.Request[vaultv1.Scope]) (*connect.Response[vaultv1.Names], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.failing(); err != nil {
		return nil, err
	}
	var names []string
	for at := range v.secrets {
		if at.project == req.Msg.GetProject() && at.environment == req.Msg.GetEnvironment() {
			names = append(names, at.name)
		}
	}
	slices.Sort(names)
	return connect.NewResponse(&vaultv1.Names{Names: names}), nil
}

func (v *Vault) Delete(_ context.Context, req *connect.Request[vaultv1.Ref]) (*connect.Response[vaultv1.Empty], error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.failing(); err != nil {
		return nil, err
	}
	delete(v.secrets, secret{req.Msg.GetProject(), req.Msg.GetEnvironment(), req.Msg.GetName()})
	return connect.NewResponse(&vaultv1.Empty{}), nil
}
