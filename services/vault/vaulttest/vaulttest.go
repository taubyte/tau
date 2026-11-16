// Package vaulttest is a vault on the network for the tests of services that read
// secrets: it answers the ones a test set, found by discovery as the vault is.
package vaulttest

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"connectrpc.com/connect"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1/vaultv1connect"
	"github.com/taubyte/tau/services/vault"
)

// Vault answers reads of the secrets a test set, and nothing else.
type Vault struct {
	vaultv1connect.UnimplementedVaultServiceHandler

	mu      sync.Mutex
	secrets map[secret]string
	asked   int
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
