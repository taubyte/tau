package registrytest_test

import (
	"fmt"
	"io"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	"github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/registry/registrytest"
)

var shop = client.Identity{Project: "c2a0d8b4-6f1e-4a43-9d22-7a8a5e9f0b11", Environment: "prod", Resource: "5f9a7c1e-2b3d-4e8f-a1c4-6d7e8f9a0b12", Commit: "c1"}

// failing is a test that records what it fails with, and stops there as a test does.
type failing struct {
	testing.TB
	failed string
}

func (f *failing) Fatal(args ...any) {
	f.failed = fmt.Sprint(args...)
	runtime.Goexit()
}

// during is what f failed with running fn, or "" when fn returned.
func (f *failing) during(fn func()) string {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
	return f.failed
}

// split is a node whose DAG is another node's.
type split struct {
	peer.Node
	dag *peer.DAGService
}

func (s split) DAG() (*peer.DAGService, error) { return s.dag, nil }

// What a build holds on its node is what the registry fetches, keeps and reads back.
func TestWhatBuiltHoldsIsKeptAndReadBack(t *testing.T) {
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	at.Start(t, service.CM, cmmock.New(cm.Defaults()).On(at.For(t, service.CM)))
	manifeststest.Serve(t, at)
	servicetest.Finds(t, at, manifests.Protocol, at.ID())
	registrytest.Serve(t, at)

	builder := servicetest.New(t, mn, at)
	servicetest.Finds(t, builder, client.Protocol, at.ID())
	c := client.New(builder)
	t.Cleanup(func() { c.Close() })

	b := []byte("what a build made")
	stored := registrytest.Built(t, builder, b)
	require.Equal(t, uint64(len(b)), stored.Size)
	require.Equal(t, builder.ID(), stored.From)

	k, err := rpctest.Again(t, func() (client.Kept, error) {
		return c.Keep(t.Context(), shop, client.Limits{}, stored)
	})
	require.NoError(t, err)
	require.Equal(t, stored.CID.String(), k.CID)

	rc, err := c.Read(t.Context(), k.CID)
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.Equal(t, b, got)
}

// A build the node cannot hold fails the test with why: its DAG will not open, will
// not take the bytes, or its pins will not keep them.
func TestABuildTheNodeCannotHoldFailsTheTest(t *testing.T) {
	mn := peertest.Net(t)
	live, gone := servicetest.New(t, mn), servicetest.New(t, mn)
	liveDAG, err := live.DAG()
	require.NoError(t, err)
	goneDAG, err := gone.DAG()
	require.NoError(t, err)
	gone.Node.Close()

	for name, n := range map[string]peer.Node{
		"node is closed":                     gone.Node,
		"pebbleds: closed":                   split{live.Node, goneDAG},
		"for registrytest: pebbleds: closed": split{gone.Node, liveDAG},
	} {
		f := &failing{TB: t}
		require.Contains(t, f.during(func() { registrytest.Built(f, n, []byte(name)) }), name)
	}
}
