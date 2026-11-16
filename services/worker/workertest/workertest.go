// Package workertest is a worker on the network for the tests of services that reach
// one: a test's engine.Answers served by engine.Serve, the wire the worker itself
// answers on, found by discovery as a worker is.
package workertest

import (
	"testing"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/worker/engine"
)

// Serve runs a as the worker of in, until the test ends.
func Serve(t testing.TB, in *servicetest.Instance, a engine.Answers) {
	t.Helper()
	serving, err := engine.Serve(t.Context(), in.Host(), a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { serving.Close() })
}
