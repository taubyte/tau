// Package buildertest is a builder on the network for the tests of services that hand
// one work: a test's client.Builder served by builder.Handler, the wire the builder
// itself answers on, found by discovery as a builder is; and a builder's own runs
// executing a test's build and publishing what it made.
package buildertest

import (
	"testing"
	"time"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/services/builder"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Serve runs b as the builder of in until the test ends, or until what it answers is
// closed, as a builder leaving.
func Serve(t testing.TB, in *servicetest.Instance, b builderclient.Builder) *rpc.Server {
	t.Helper()
	srv, err := rpc.Listen(t.Context(), in.Host(), builderclient.Protocol, builder.Handler(b))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv
}

// Assets is where a builder's runs keep what they built, and their logs.
type Assets interface {
	builder.Assets
}

// Logs is where a builder's runs keep their logs while they are held, and how long a
// sealed one is still followed; zero is the builder's default.
type Logs struct {
	Dir        string
	KeepSealed time.Duration
}

// Runs is a builder's runs on in executing exec, keeping what they make in assets
// when there is one, publishing it to the manifests in's discovery finds, stamped by
// clock, until the test ends.
func Runs(t testing.TB, in *servicetest.Instance, exec builderclient.Executor, assets Assets, clock builder.Clock, logs Logs) builderclient.Builder {
	t.Helper()
	var keep builder.Assets
	if assets != nil {
		keep = assets
	}
	table := manifests.New(in).Table()
	t.Cleanup(func() { table.Close() })
	runs, err := builder.NewRuns(exec, keep, table, clock, builder.Logs{Dir: logs.Dir, KeepSealed: logs.KeepSealed})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runs.Close() })
	return runs
}
