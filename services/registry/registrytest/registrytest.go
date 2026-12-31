// Package registrytest is the registry on the network for the tests of services that
// keep or read artifacts: a real registry node, found by discovery as the registry
// is. It reads the region's settings from cm, which a test runs where the registry
// can find it.
package registrytest

import (
	"bytes"
	"context"
	"testing"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/services/registry"
	"github.com/taubyte/tau/services/registry/client"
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

// Built is b held on n's DAG, pinned until the test ends, as a keep names it for the
// registry to fetch.
func Built(t testing.TB, n peer.Node, b []byte) client.Stored {
	t.Helper()
	ctx := context.Background()
	dag, err := n.DAG()
	if err != nil {
		t.Fatal(err)
	}
	w := n.Pins().Writing(dag)
	defer w.Release()
	nd, err := w.AddFile(ctx, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Pin(ctx, "registrytest", nd.Cid(), peer.Tree); err != nil {
		t.Fatal(err)
	}
	return client.Stored{CID: nd.Cid(), Size: uint64(len(b)), From: n.ID()}
}
