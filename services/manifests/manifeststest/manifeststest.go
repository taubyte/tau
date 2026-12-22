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

// PublishArtifact is a's pointer published, as plm publishes a build that returned.
func (r *Register) PublishArtifact(t testing.TB, a client.Artifact) {
	t.Helper()
	r.until(t, "publishing "+a.Project+"/"+a.Environment+"'s "+a.Resource, func() error {
		return r.table.PublishArtifact(t.Context(), a)
	})
}

// until retries do while manifests is still being found, failing the test on what
// it last answered.
func (r *Register) until(t testing.TB, what string, do func() error) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := do()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("manifeststest: %s: %v", what, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
