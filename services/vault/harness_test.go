package vault

import (
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	keyringclient "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/keyringtest"
	vaultclient "github.com/taubyte/tau/services/vault/client"
)

// cloud is n nodes each running the keyring and the vault, beside a cm for the
// region's cm.
type cloud struct {
	t        *testing.T
	mn       *taupeer.Mocknet
	nodes    []*servicetest.Instance
	vaults   []*server
	keyrings []*keyringtest.Keyring
	// readers are the nodes running nothing that clients were made on.
	readers []*servicetest.Instance
}

// faults is how many faults the network has made between the cloud's nodes. A step
// whose exact outcome needs every stream of it carried intact reads it before and
// after.
func (c *cloud) faults() uint64 {
	all := append(slices.Clone(c.nodes), c.readers...)
	var n uint64
	for i, a := range all {
		for _, b := range all[i+1:] {
			n += c.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

func newCloud(t *testing.T, n int, opts ...Option) *cloud {
	t.Helper()
	return newCloudWith(t, n, nil, Config{}, opts...)
}

// newCloudWith is newCloud with its keyring configured.
func newCloudWith(t *testing.T, n int, rings []keyringtest.Option, section Config, opts ...Option) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t)}
	for range n {
		in := servicetest.New(t, c.mn, c.nodes...)
		in.Start(t, service.CM, cmmock.New(cm.Defaults()).On(in.For(t, service.CM)))
		c.keyrings = append(c.keyrings, keyringtest.Serve(t, in, rings...))
		in.Configure(Descriptor.Name, func(into any) error {
			*into.(*Config) = section
			return nil
		})
		v, err := New(in.For(t, Descriptor.Name), opts...)
		require.NoError(t, err)
		in.Start(t, Descriptor.Name, v)
		c.nodes = append(c.nodes, in)
		c.vaults = append(c.vaults, v.(*server))
	}
	// The keyring has a ring over every node before anything is sealed.
	peek := keyringclient.New(c.nodes[0])
	t.Cleanup(func() { peek.Close() })
	require.Eventually(t, func() bool {
		for _, id := range peek.Known() {
			api, err := peek.At(id)
			if err != nil {
				continue
			}
			res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
			if err == nil && len(res.Msg.GetRings()) > 0 && len(res.Msg.GetRings()[0].GetPeers()) == n {
				return true
			}
		}
		return false
	}, 90*time.Second, 50*time.Millisecond, "the keyring never made a ring over every node")
	// and every node of it knows a leader to write a key through.
	require.Eventually(t, func() bool {
		known := peek.Known()
		if len(known) != n {
			return false
		}
		for _, id := range known {
			api, err := peek.At(id)
			if err != nil {
				return false
			}
			res, err := api.Health(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
			if err != nil || !res.Msg.GetHealthy() {
				return false
			}
		}
		return true
	}, 90*time.Second, 50*time.Millisecond, "the keyring never had a leader every node knows")
	return c
}

// client is a node running nothing, reaching the vault by discovery and waiting for
// it for reachFor.
func (c *cloud) client() *vaultclient.Client {
	c.t.Helper()
	in := servicetest.New(c.t, c.mn, c.nodes...)
	rpc.SetRetry(in.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	c.readers = append(c.readers, in)
	cl := vaultclient.New(in.Node)
	c.t.Cleanup(func() { cl.Close() })
	return cl
}

// reachFor is how long a client that must get through waits for a vault it cannot
// reach yet: longer than the network's longest cut.
const reachFor = 3 * time.Second

// set is cl.Set, sent again as its callers send it.
func set(t *testing.T, cl *vaultclient.Client, project, environment, name, value string) error {
	return rpctest.Sent(t, func() error { return cl.Set(t.Context(), project, environment, name, []byte(value)) })
}

// unset is cl.Delete, sent again as its callers send it.
func unset(t *testing.T, cl *vaultclient.Client, project, environment, name string) error {
	return rpctest.Sent(t, func() error { return cl.Delete(t.Context(), project, environment, name) })
}

// secret is cl.Secret, sent again as its callers send it.
func secret(t *testing.T, cl *vaultclient.Client, project, environment, name string) (string, error) {
	return rpctest.Again(t, func() (string, error) { return cl.Secret(t.Context(), project, environment, name) })
}

// beside is a client on vault node i, which calls its vault directly.
func (c *cloud) beside(i int) *vaultclient.Client {
	c.t.Helper()
	cl := vaultclient.New(c.nodes[i].Node)
	c.t.Cleanup(func() { cl.Close() })
	return cl
}
