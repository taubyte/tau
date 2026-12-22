package vaulttest

import (
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	vaultservice "github.com/taubyte/tau/services/vault"
)

// Real runs the vault itself on in until the test ends, for a test about what a
// reader makes of the vault's own answers and notices. It seals under the keyring,
// which a test runs where the vault can find it.
func Real(t testing.TB, in *servicetest.Instance) {
	t.Helper()
	v, err := vaultservice.New(in.For(t, service.Vault))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.Vault, v)
}
