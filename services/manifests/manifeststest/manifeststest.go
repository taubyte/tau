// Package manifeststest is manifests on the network for the tests of services that
// read projects: a real manifests node, holding what a test publishes through its
// client, found by discovery as manifests is.
package manifeststest

import (
	"testing"
	"time"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/client"
)

// Register is a manifests node a test publishes to.
type Register struct {
	client *client.Client
}

// Serve runs manifests on in until the test ends.
func Serve(t testing.TB, in *servicetest.Instance) *Register {
	t.Helper()
	reg, err := manifests.New(in.For(t, client.Descriptor.Name))
	if err != nil {
		t.Fatal(err)
	}
	in.Start(t, client.Descriptor.Name, reg)
	c, err := client.NewClient(in.Host(), in.ID())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &Register{client: c}
}

// Publish is p published, as a build publishes one.
func (r *Register) Publish(t testing.TB, p client.Publication) client.ObjectID {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		id, err := r.client.Publish(t.Context(), p)
		if err == nil {
			return id
		}
		if time.Now().After(deadline) {
			t.Fatalf("manifeststest: publishing %s/%s: %v", p.Project, p.Environment, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
