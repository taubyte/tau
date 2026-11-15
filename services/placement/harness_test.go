package placement

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/stats"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/manifests"
)

// idOf is a resource's id as tcc derives it: the CIDv0 of its bare name.
func idOf(t *testing.T, name string) string {
	t.Helper()
	h, err := multihash.Sum([]byte(name), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return h.B58String()
}

// project is a compiled project of one log, as manifests publishes it.
type project struct{ id, log string }

func shop(t *testing.T) project {
	return project{id: idOf(t, "shop"), log: idOf(t, "audit")}
}

func (p project) compiled(t *testing.T) []byte {
	t.Helper()
	doc := map[string]any{
		"object": map[string]any{
			"id": p.id, "name": "shop",
			"sync": map[string]any{p.log: map[string]any{"name": "audit", "type": "log", "log": map[string]any{"consensus": "raft"}}},
		},
		// The index tcc emits is what makes an id addressable.
		"indexes": map[string]any{
			"projects/" + p.id + "/sync/audit/links": []any{"branches/main/projects/" + p.id + "/sync/" + p.log},
		},
	}
	b, err := json.Marshal(doc)
	require.NoError(t, err)
	return b
}

// handle is the project's log as placement is asked about it.
func (p project) handle() string { return specs.Handle(p.id, "prod", p.log) }

// seenNodes stands in for the stats service beside placement: since when it last
// heard each node.
type seenNodes struct {
	mu    sync.Mutex
	nodes []stats.Node
}

func (s *seenNodes) Start(context.Context, service.Host) error { return nil }
func (s *seenNodes) Close() error                              { return nil }

func (s *seenNodes) All() []stats.Node {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]stats.Node(nil), s.nodes...)
}

func (s *seenNodes) heard(peer string, age time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes = append(s.nodes, stats.Node{Peer: peer, Age: age})
}

// quick is a policy whose reports go stale and whose nodes are forgotten within a
// test.
func quick() settings.Region {
	r := settings.Defaults()
	r.PlacementStale, r.PlacementGone = 300*time.Millisecond, 600*time.Millisecond
	return r
}

// cloud is n nodes each running placement, the first manifests too with shop
// published, beside a cm answering the region's settings.
type cloud struct {
	t      *testing.T
	mn     *taupeer.Mocknet
	nodes  []*servicetest.Instance
	places []*server
	stats  []*seenNodes
	shop   project
}

func newCloud(t *testing.T, n int, region settings.Region, opts ...Option) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t), shop: shop(t)}
	for i := range n {
		in := servicetest.New(t, c.mn, c.nodes...)
		in.Serve(settings.Protocol, cmmock.New(region))
		if i == 0 {
			reg := manifests.New()
			in.Start(t, manifests.Descriptor.Name, reg)
			_, err := reg.Local().Publish(t.Context(), manifests.Publication{Project: c.shop.id, Environment: "prod", Revision: 1, Compiled: c.shop.compiled(t)})
			require.NoError(t, err)
		}
		seen := &seenNodes{}
		in.Start(t, "stats", seen)
		p := New(append([]Option{withSweep(50 * time.Millisecond)}, opts...)...)
		in.Start(t, Descriptor.Name, p)
		c.nodes = append(c.nodes, in)
		c.places = append(c.places, p.(*server))
		c.stats = append(c.stats, seen)
	}
	require.Eventually(t, func() bool { return c.leader() != nil }, 60*time.Second, 20*time.Millisecond, "placement's group never elected a leader")
	return c
}

// leader is the placement node leading the group, or nil.
func (c *cloud) leader() *server {
	for _, p := range c.places {
		if p.db.Group().IsLeader() {
			return p
		}
	}
	return nil
}

// follower is a placement node not leading the group.
func (c *cloud) follower() *server {
	for _, p := range c.places {
		if !p.db.Group().IsLeader() {
			return p
		}
	}
	return nil
}

// outside is a node running nothing, reaching placement by discovery as name.
func (c *cloud) outside(name string) (*Client, *servicetest.Instance) {
	c.t.Helper()
	in := servicetest.New(c.t, c.mn, c.nodes...)
	cl := NewClient(servicetest.As(in, name))
	c.t.Cleanup(func() { cl.Close() })
	return cl, in
}
