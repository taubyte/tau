// Package manifeststest is manifests on the network for the tests of services that
// read projects: a real manifests node, holding what a test publishes through its
// client, found by discovery as manifests is.
package manifeststest

import (
	"errors"
	"testing"
	"time"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/client"
)

// Register is a manifests node a test publishes to.
type Register struct {
	table *client.Reached
}

// Serve runs manifests on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) *Register {
	t.Helper()
	reg, err := manifests.New(in.For(t, client.Descriptor.Name))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, client.Descriptor.Name, reg)
	table := client.New(in).Table()
	t.Cleanup(func() { table.Close() })
	return &Register{table: table}
}

// Publish is p published, as a build publishes one.
func (r *Register) Publish(t testing.TB, p client.Publication) client.ObjectID {
	t.Helper()
	var id client.ObjectID
	r.until(t, "publishing "+p.Project+"/"+p.Environment, func() (err error) {
		id, err = r.table.Publish(t.Context(), p)
		return err
	})
	return id
}

// until sends do again while manifests is still being found, or its answer is one to
// send again, failing the test on any other answer, or what it last answered.
func (r *Register) until(t testing.TB, what string, do func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := do()
		if err == nil {
			return
		}
		if !rpctest.SendAgain(err) && !errors.Is(err, service.ErrNoneRuns) || time.Now().After(deadline) {
			t.Fatalf("manifeststest: %s: %v", what, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
