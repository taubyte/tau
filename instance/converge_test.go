package instance

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/services/database"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/storage"
)

// SERVICES START IN ANY ORDER, ON ONE NODE OR APART, AND CONVERGE: a service's Start
// waits on no other, and a service needing another gets going once discovery finds
// it, which it answers only once it can serve.

// unstarted is a node on p handed services in order, built and not started.
func unstarted(t *testing.T, p peer.Node, root string, cfg Config, services []service.Service) *Instance {
	t.Helper()
	n, err := New(p, rootedIn(t, loopbackDNS(cfg), root), services, withKVDB(&memFactory{}), withRaft(raft.MockGroups{}))
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	return n
}

// starts starts n, which returns without waiting on any service it does not run.
func starts(t *testing.T, n *Instance) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- n.Start(t.Context()) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("Start waited on a service")
	}
}

// listens waits until n serves id.
func listens(t *testing.T, n *Instance, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool { return rpc.Serves(n.Host(), id) }, 30*time.Second, 20*time.Millisecond, "%s never got going", id)
}

func TestServicesOnANodeConvergeInAnyOrder(t *testing.T) {
	cmLast := func(all []service.Service) {
		slices.SortStableFunc(all, func(a, b service.Service) int {
			switch {
			case a.Descriptor().Name == service.CM:
				return 1
			case b.Descriptor().Name == service.CM:
				return -1
			}
			return 0
		})
	}
	orders := map[string]func([]service.Service){"cm last": cmLast}
	for seed := range uint64(3) {
		orders[fmt.Sprint("shuffled ", seed)] = func(all []service.Service) {
			rand.New(rand.NewPCG(seed, 1)).Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
		}
	}
	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			mn := peertest.Net(t)
			all := ships().all
			order(all)
			n := unstarted(t, linkedPeers(t, mn, 1)[0], t.TempDir(), Config{Services: []string{
				service.Keyring, service.CM, service.Stats, service.Manifests, service.Database, service.Storage,
			}}, all)
			starts(t, n)
			listens(t, n, database.Protocol)
			listens(t, n, storage.Protocol)
		})
	}
}

func TestServicesConvergeOnceWhatTheyNeedStartsElsewhere(t *testing.T) {
	mn := peertest.Net(t)
	peers := linkedPeers(t, mn, 2)
	needing := unstarted(t, peers[0], t.TempDir(), Config{Services: []string{service.Stats, service.Manifests, service.Database, service.Storage}}, ships().all)
	starts(t, needing)
	require.Never(t, func() bool { return rpc.Serves(needing.Host(), database.Protocol) }, time.Second, 50*time.Millisecond,
		"database served before it heard the region's settings")

	cm := unstarted(t, peers[1], t.TempDir(), Config{Services: []string{service.CM, service.Stats}}, ships().all)
	starts(t, cm)
	listens(t, needing, database.Protocol)
	listens(t, needing, storage.Protocol)
}

// A node keeps its genesis.yaml until what its services took from it is kept, under
// a keyring that may boot later on another node.
func TestGenesisStaysUntilAKeyringBootedLaterKeepsWhatItCarries(t *testing.T) {
	mn := peertest.Net(t)
	peers := linkedPeers(t, mn, 2)
	key, err := keyring.GenerateGenesis()
	require.NoError(t, err)
	carried := genesis.File{Key: key, Secrets: map[string]map[string]string{
		service.Auth: {"admin-password": "pw"},
		service.CM:   {"note": "kept"},
	}}

	root := t.TempDir()
	path := filepath.Join(root, genesis.Name)
	require.NoError(t, carried.Write(path))
	taking := unstarted(t, peers[0], root, Config{Services: []string{service.CM, service.Auth, service.Stats}, CloudFqdn: "tau.example.io"}, ships().all)
	starts(t, taking)
	require.Never(t, func() bool {
		_, err := os.Stat(path)
		return err != nil
	}, time.Second, 50*time.Millisecond, "genesis.yaml was removed before what it carries was kept")

	ringRoot := t.TempDir()
	require.NoError(t, carried.Write(filepath.Join(ringRoot, genesis.Name)))
	starts(t, unstarted(t, peers[1], ringRoot, Config{Services: []string{service.Keyring, service.Stats}}, ships().all))

	require.Eventually(t, func() bool {
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}, 30*time.Second, 50*time.Millisecond, "genesis.yaml outlived what it carries being kept")
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(root, genesis.Booted))
		return err == nil
	}, 5*time.Second, 20*time.Millisecond, "the boot was not recorded once genesis.yaml was kept")
}
