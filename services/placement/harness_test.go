package placement

import (
	"context"
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/specs"
	tcc "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/manifests"
)

// idOf is a resource id for a bare name: the same name, the same UUID.
func idOf(t *testing.T, name string) string {
	t.Helper()
	return uuid.NewHash(sha256.New(), uuid.NameSpaceOID, []byte(name), 8).String()
}

// project is a compiled project of one log, as manifests publishes it.
type project struct{ id, log string }

func shop(t *testing.T) project {
	return project{id: idOf(t, "shop"), log: idOf(t, "audit")}
}

func (p project) compiled(t *testing.T) []byte {
	t.Helper()
	fs := fsys.NewMem()
	for path, doc := range map[string]string{
		"/project.yaml":    "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/sync/audit.yaml": "id: " + p.log + "\nlog:\n    consensus: raft\n",
	} {
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	return compile(t, tcc.WithVirtual(fs, "/"), tcc.WithProject(p.id))
}

// compile is what tcc makes of a project, as the bytes manifests holds.
func compile(t *testing.T, opts ...tcc.Option) []byte {
	t.Helper()
	c, err := tcc.New(append([]tcc.Option{tcc.WithBranch("main")}, opts...)...)
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	b, err := specs.Encode(mapped)
	require.NoError(t, err)
	return b
}

// handle is the project's log as placement is asked about it.
func (p project) handle() string { return specs.Handle(p.id, "prod", p.log) }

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
	shop   project
	reg    manifests.Service
	region settings.Region
	// deployments is what the test deployed, by project/environment, as the kernel
	// asks about it.
	deployments map[string]*deployment
}

// deployment is what a test published of one deployment: whether it is placed in the
// region, and the resources of it the test placed there, by id, each within its
// bounds.
type deployment struct {
	here      bool
	resources map[string]bounds
}

// lasting is a test whose context outlives its body, ending after the cleanups
// registered once it is made: a test's own context ends before any cleanup, and the
// kernel asks the cloud's nodes, over the network, in one.
type lasting struct {
	testing.TB
	ctx context.Context
}

func (l lasting) Context() context.Context { return l.ctx }

func lastingOf(t *testing.T) lasting {
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	t.Cleanup(cancel)
	return lasting{TB: t, ctx: ctx}
}

// newCloud is a cloud the kernel rechecks once the test is done.
func newCloud(t *testing.T, n int, region settings.Region, opts ...Option) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t), shop: shop(t), region: region, deployments: map[string]*deployment{}}
	tb := lastingOf(t)
	for i := range n {
		in := servicetest.New(tb, c.mn, c.nodes...)
		in.Start(tb, service.CM, cmmock.New(region).On(in.For(tb, service.CM)))
		if i == 0 {
			reg, err := manifests.New(in.For(tb, manifests.Descriptor.Name))
			require.NoError(t, err)
			c.reg = reg
			in.Start(tb, manifests.Descriptor.Name, c.reg)
			c.publish(c.shop.id, c.shop.compiled(t), c.shop.log)
		}
		p, err := New(in.For(tb, Descriptor.Name), append([]Option{withSweep(50 * time.Millisecond)}, opts...)...)
		require.NoError(t, err)
		in.Start(tb, Descriptor.Name, p)
		c.nodes = append(c.nodes, in)
		c.places = append(c.places, p.(*server))
	}
	require.Eventually(t, func() bool { return c.leader() != nil }, 60*time.Second, 20*time.Millisecond, "placement's group never elected a leader")
	t.Cleanup(c.recheck)
	return c
}

// publish publishes a compiled project in the region, with the resources of it the
// test places there.
func (c *cloud) publish(id string, compiled []byte, resources ...string) {
	c.t.Helper()
	_, err := c.reg.Local().Publish(c.t.Context(), manifests.Publication{Project: id, Environment: "prod", Revision: 1, Compiled: compiled})
	require.NoError(c.t, err)
	d := c.deployed(id, true)
	for _, r := range resources {
		d.resources[r] = bounds{least: 1}
	}
}

// scaled is the bounds a project's resource was published with, as the kernel asks
// about it.
func (c *cloud) scaled(id, resource string, b bounds) { c.deployed(id, true).resources[resource] = b }

// deployed is the deployment of a project's prod the test made, placed here or not.
func (c *cloud) deployed(id string, here bool) *deployment {
	d, ok := c.deployments[id+"/prod"]
	if !ok {
		d = &deployment{resources: map[string]bounds{}}
		c.deployments[id+"/prod"] = d
	}
	d.here = here
	return d
}

// place publishes compiled as a revision of a project's prod placed in the region,
// and withdraw as one placed nowhere.
func (c *cloud) place(id string, revision uint64, compiled []byte) {
	c.t.Helper()
	c.publishViews(id, revision, compiled, []manifests.View{{Destination: tcc.DefaultRegion, Compiled: compiled}})
	c.deployed(id, true)
}

func (c *cloud) withdraw(id string, revision uint64, compiled []byte) {
	c.t.Helper()
	c.publishViews(id, revision, compiled, []manifests.View{})
	c.deployed(id, false)
}

func (c *cloud) publishViews(id string, revision uint64, compiled []byte, views []manifests.View) {
	c.t.Helper()
	_, err := c.reg.Local().Publish(c.t.Context(), manifests.Publication{Project: id, Environment: "prod", Revision: revision, Compiled: compiled, Views: views})
	require.NoError(c.t, err)
}

// corpus is a project of instance/dream/projects compiled as a push of project would,
// the way manifests is handed it.
func corpus(t *testing.T, project, dir string) []byte {
	t.Helper()
	return compile(t, tcc.WithLocal(filepath.Join("..", "..", "instance", "dream", "projects", dir)), tcc.WithProject(project))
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
