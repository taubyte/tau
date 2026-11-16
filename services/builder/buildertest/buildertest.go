// Package buildertest is a builder on the network for the tests of services that hand
// one work: a test's run.Builder served by builder.Handler, the wire the builder itself
// answers on, found by discovery as a builder is.
package buildertest

import (
	"testing"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/services/builder"
	"github.com/taubyte/tau/services/plm/descriptor"
	"github.com/taubyte/tau/services/plm/run"
)

// Serve runs b as the builder of in until the test ends, or until what it answers is
// closed, as a builder leaving.
func Serve(t testing.TB, in *servicetest.Instance, b run.Builder) *rpc.Server {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), in.Host(), descriptor.BuilderProtocol, builder.Handler(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}
