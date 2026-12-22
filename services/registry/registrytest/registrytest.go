// Package registrytest is the registry on the network for the tests of services that
// keep or read artifacts: a real registry node, found by discovery as the registry
// is. It reads the region's settings from cm, which a test runs where the registry
// can find it.
package registrytest

import (
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/registry"
)

// Serve runs the registry on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) {
	t.Helper()
	s, err := registry.New(in.For(t, service.Registry))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.Registry, s)
}
