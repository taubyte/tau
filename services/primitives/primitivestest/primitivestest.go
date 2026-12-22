// Package primitivestest is primitives on the network for the tests of services that
// send to queues and append to logs: a real primitives node, found by discovery as
// primitives is.
package primitivestest

import (
	"context"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/primitives"
)

// Serve runs primitives on in until the test ends, once its group has a leader: the
// group forms off the request path, and a send before it would be refused as
// forming.
func Serve(t testing.TB, in *servicetest.Instance) {
	t.Helper()
	s, err := primitives.New(in.For(t, service.Primitives))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, service.Primitives, s)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if err := s.WaitForLeader(ctx); err != nil {
		t.Fatalf("primitivestest: the group never had a leader: %v", err)
	}
}
