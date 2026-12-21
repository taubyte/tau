package vault

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/secrets"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/keyring"
	vaultclient "github.com/taubyte/tau/services/vault/client"
)

// cloud is n nodes each running the keyring and the vault, beside a cm for the
// region's cm.
type cloud struct {
	t        *testing.T
	mn       *taupeer.Mocknet
	nodes    []*servicetest.Instance
	vaults   []*server
	keyrings []interface{ Close() error }
}

func newCloud(t *testing.T, n int, opts ...Option) *cloud {
	t.Helper()
	return newCloudWith(t, n, nil, Config{}, opts...)
}

// newCloudWith is newCloud with its keyring configured.
func newCloudWith(t *testing.T, n int, rings []keyring.Option, section Config, opts ...Option) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t)}
	for range n {
		in := servicetest.New(t, c.mn, c.nodes...)
		in.Start(t, service.CM, cmmock.New(cm.Defaults()).On(in.For(t, service.CM)))
		k, err := keyring.New(in.For(t, keyring.Descriptor.Name), rings...)
		require.NoError(t, err)
		in.Start(t, keyring.Descriptor.Name, k)
		c.keyrings = append(c.keyrings, k)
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
	peek := secrets.OnHost(servicetest.As(c.nodes[0], "peek"))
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

// client is a node running nothing, reaching the vault by discovery.
func (c *cloud) client() *vaultclient.Client {
	c.t.Helper()
	in := servicetest.New(c.t, c.mn, c.nodes...)
	cl := vaultclient.NewClient(servicetest.As(in, "client"))
	c.t.Cleanup(func() { cl.Close() })
	return cl
}

// beside is a client on vault node i, which calls its vault directly.
func (c *cloud) beside(i int) *vaultclient.Client {
	c.t.Helper()
	cl := vaultclient.NewClient(servicetest.As(c.nodes[i], "beside"))
	c.t.Cleanup(func() { cl.Close() })
	return cl
}
