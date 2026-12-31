package client_test

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/genesis"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1/keyringv1connect"
	"github.com/taubyte/tau/services/keyring"
	"github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/client/tdh"
)

// memory is a Store in a map, its Replace a compare-and-swap.
type memory struct {
	mu   sync.Mutex
	kept map[string][]byte
}

func newMemory() *memory { return &memory{kept: map[string][]byte{}} }

func (m *memory) Get(_ context.Context, name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.kept[name]
	if !ok {
		return nil, client.ErrNotFound
	}
	return bytes.Clone(v), nil
}

func (m *memory) Put(_ context.Context, name string, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.kept[name] = bytes.Clone(sealed)
	return nil
}

func (m *memory) Replace(_ context.Context, name string, old, sealed []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !bytes.Equal(m.kept[name], old) {
		return client.ErrChanged
	}
	m.kept[name] = bytes.Clone(sealed)
	return nil
}

func (m *memory) Delete(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kept, name)
	return nil
}

func (m *memory) List(_ context.Context, prefix string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for k := range m.kept {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, nil
}

// cloud is keyring nodes, and a node running none that reaches them by discovery.
type cloud struct {
	t     *testing.T
	mn    *taupeer.Mocknet
	keyed []*servicetest.Instance
	rings []interface{ Close() error }
	// node runs no keyring; nodes is the keyring as it reaches it.
	node  *servicetest.Instance
	nodes *client.Client
}

func newCloud(t *testing.T, n int, opts ...keyring.Option) *cloud {
	t.Helper()
	return newCloudFrom(t, n, "", opts...)
}

// newCloudFrom is a cloud whose nodes each found a genesis.yaml carrying the
// genesis key on their first boot, or none when it is empty.
func newCloudFrom(t *testing.T, n int, key string, opts ...keyring.Option) *cloud {
	t.Helper()
	mn := peertest.Net(t)
	c := &cloud{t: t, mn: mn}
	for range n {
		in := servicetest.New(t, mn, c.keyed...)
		if key != "" {
			require.NoError(t, genesis.File{Key: key}.Write(filepath.Join(in.Root(), genesis.Name)))
		}
		s, err := keyring.New(in.For(t, keyring.Descriptor.Name), opts...)
		require.NoError(t, err)
		in.Start(t, keyring.Descriptor.Name, s)
		c.keyed = append(c.keyed, in)
		c.rings = append(c.rings, s)
	}
	c.node = servicetest.New(t, mn, c.keyed...)
	c.nodes = client.New(c.node)
	t.Cleanup(func() { c.nodes.Close() })
	c.awaitRing(n)
	return c
}

// awaitRing waits until the client is offered a ring over n live peers.
func (c *cloud) awaitRing(n int) *keyringv1.Ring {
	c.t.Helper()
	var ring *keyringv1.Ring
	require.Eventually(c.t, func() bool {
		rings, err := c.nodes.Offered(c.t.Context())
		if err != nil || len(rings) == 0 || rings[0].GetLive() != uint32(n) || len(rings[0].GetPeers()) != n {
			return false
		}
		ring = rings[0]
		return true
	}, 90*time.Second, 50*time.Millisecond, "the keyring never offered a ring over %d peers", n)
	require.Eventually(c.t, func() bool {
		known := c.nodes.Known()
		if len(known) != n {
			return false
		}
		for _, id := range known {
			api, err := c.nodes.At(id)
			if err != nil {
				return false
			}
			res, err := api.Rings(c.t.Context(), connect.NewRequest(&keyringv1.Empty{}))
			if err != nil || !slices.ContainsFunc(res.Msg.GetRings(), func(r *keyringv1.Ring) bool { return r.GetId() == ring.GetId() }) {
				return false
			}
		}
		return true
	}, 90*time.Second, 50*time.Millisecond, "ring %s never reached every keyring node", ring.GetId())
	c.awaitOneGroup(ring)
	return ring
}

// awaitOneGroup waits until the keyring nodes keep one state: a key stored through
// one node reads back through every other. Groups formed apart deal the same ring,
// its round named by epoch and peers, so only a write tells one keyring from two.
func (c *cloud) awaitOneGroup(ring *keyringv1.Ring) {
	c.t.Helper()
	ctx := c.t.Context()
	ref := &keyringv1.KeyRef{Owner: "harness", Name: []string{"one-group"}}
	public := tdh.Group.NewElement()
	require.NoError(c.t, public.UnmarshalBinary(ring.GetPublic()))
	w, err := tdh.Wrap(public, bytes.Repeat([]byte{1}, 32), client.KeyAAD(ref, ring.GetId()))
	require.NoError(c.t, err)
	var through keyringv1connect.KeyringServiceClient
	var probe *keyringv1.StoredKey
	require.Eventually(c.t, func() bool {
		known := c.nodes.Known()
		if len(known) == 0 {
			return false
		}
		api, err := c.nodes.At(known[0])
		if err != nil {
			return false
		}
		stored, err := api.Store(ctx, connect.NewRequest(&keyringv1.StoreRequest{Ref: ref, Ring: ring.GetId(), R: w.R, Encrypted: w.WrappedDEK}))
		if err != nil {
			return false
		}
		through, probe = api, stored.Msg.GetNewest()
		for _, id := range known[1:] {
			other, err := c.nodes.At(id)
			if err != nil {
				return false
			}
			if _, err := other.Key(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref, Version: stored.Msg.GetNewest().GetVersion()})); err != nil {
				return false
			}
		}
		return true
	}, 90*time.Second, 50*time.Millisecond, "the keyring nodes never came to keep one state")
	require.NoError(c.t, rpctest.Sent(c.t, func() error {
		_, err := through.Release(ctx, connect.NewRequest(&keyringv1.KeyRequest{Ref: ref, Version: probe.GetVersion(), Copy: probe.GetCopy()}))
		return err
	}))
}

// faults is how many faults the network has made between the cloud's nodes. A step
// whose exact outcome needs every stream of it carried intact reads it before and
// after.
func (c *cloud) faults() uint64 {
	all := append([]*servicetest.Instance{c.node}, c.keyed...)
	var n uint64
	for i, a := range all {
		for _, b := range all[i+1:] {
			n += c.mn.Faulted(a.ID(), b.ID())
		}
	}
	return n
}

// as is owner's secrets in store, through a client of the node running no keyring.
func (c *cloud) as(owner string, store client.Store, opts ...client.SecretsOption) *client.Secrets {
	c.t.Helper()
	s, err := client.New(c.node).Secrets(store, owner, opts...)
	require.NoError(c.t, err)
	c.t.Cleanup(func() { s.Close() })
	return s
}

func (c *cloud) secrets(store client.Store, opts ...client.SecretsOption) *client.Secrets {
	c.t.Helper()
	return c.as("vault", store, opts...)
}

// set is s.Set, sent again as its callers send it.
func set(t *testing.T, s *client.Secrets, key, name, value string) error {
	return rpctest.Sent(t, func() error { return s.Set(t.Context(), key, name, []byte(value)) })
}

// get is s.Get, sent again as its callers send it.
func get(t *testing.T, s *client.Secrets, name string) ([]byte, error) {
	return rpctest.Again(t, func() ([]byte, error) { return s.Get(t.Context(), name) })
}

// alone is a client on a node that finds no keyring.
func alone(t *testing.T) *client.Client {
	t.Helper()
	c := client.New(servicetest.New(t, peertest.Net(t)))
	t.Cleanup(func() { c.Close() })
	return c
}

// fakeClock is a clock a test moves by hand.
type fakeClock struct {
	mu sync.Mutex
	at time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{at: time.Unix(1_700_000_000, 0)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}
