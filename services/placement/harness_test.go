package placement

import (
	"context"
	"crypto/sha256"
	"maps"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/proto/codec"
	projectv1 "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	raftv1 "github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/raft/v1/raftv1connect"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/specs"
	tcc "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	"github.com/taubyte/tau/services/placement/client"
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
func quick() cm.Region {
	r := cm.Defaults()
	r.PlacementStale, r.PlacementGone = 300*time.Millisecond, 600*time.Millisecond
	return r
}

// cloud is n nodes each running placement, the first manifests too with shop
// published, beside a cm answering the region's cm.
type cloud struct {
	t      *testing.T
	mn     *taupeer.Mocknet
	nodes  []*servicetest.Instance
	places []*server
	shop   project
	reg    *manifeststest.Register
	region cm.Region
	// deployments is what the test deployed, by project/environment, as the kernel
	// asks about it.
	deployments map[string]*deployment
}

// deployment is what a test published of one deployment: whether it is placed in the
// region, and the resources of it the test placed there.
type deployment struct {
	here      bool
	resources scales
}

// scales is the resources of a deployment a test places in the region, by id, each
// within the scale its declaration gives it.
type scales map[string]scale

// idsOf is every resource's id in a compiled project, read from its message: a
// resource is a message declaring an id, kept in a map under that id.
type idsOf []string

func (ids *idsOf) walk(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			for i := range v.List().Len() {
				ids.walk(v.List().Get(i).Message())
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			resource := fd.MapValue().Message().Fields().ByName("id") != nil
			v.Map().Range(func(k protoreflect.MapKey, e protoreflect.Value) bool {
				if resource {
					*ids = append(*ids, k.String())
				}
				ids.walk(e.Message())
				return true
			})
		case fd.Message() != nil && !fd.IsMap():
			ids.walk(v.Message())
		}
		return true
	})
}

func idsIn(t testing.TB, compiled []byte) []string {
	t.Helper()
	var doc projectv1.Compiled
	require.NoError(t, proto.Unmarshal(compiled, &doc))
	var ids idsOf
	ids.walk(doc.GetObject().ProtoReflect())
	return ids
}

// complete is resources naming every resource of compiled, and nothing else: whether
// a resource is deployed here is the test's to say.
func (c *cloud) complete(compiled []byte, resources scales) {
	c.t.Helper()
	require.ElementsMatch(c.t, idsIn(c.t, compiled), slices.Collect(maps.Keys(resources)),
		"the test placed a project without the scale of each of its resources")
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
func newCloud(t *testing.T, n int, region cm.Region, opts ...Option) *cloud {
	t.Helper()
	c := &cloud{t: t, mn: peertest.Net(t), shop: shop(t), region: region, deployments: map[string]*deployment{}}
	tb := lastingOf(t)
	for i := range n {
		in := servicetest.New(tb, c.mn, c.nodes...)
		in.Start(tb, service.CM, cmmock.New(region).On(in.For(tb, service.CM)))
		if i == 0 {
			c.reg = manifeststest.Serve(tb, in)
			c.publish(c.shop.id, c.shop.compiled(t), scales{c.shop.log: {least: 1}})
		}
		p, err := New(in.For(tb, client.Descriptor.Name), append([]Option{withSweep(50 * time.Millisecond)}, opts...)...)
		require.NoError(t, err)
		in.Start(tb, client.Descriptor.Name, p)
		c.nodes = append(c.nodes, in)
		c.places = append(c.places, p.(*server))
	}
	require.Eventually(t, func() bool { return c.oneGroup() && c.leader() != nil }, 60*time.Second, 20*time.Millisecond, "placement's nodes never made one group with a leader")
	t.Cleanup(c.recheck)
	return c
}

// publish publishes a compiled project in the region, with the resources of it the
// test places there, as the kernel asks about them.
func (c *cloud) publish(id string, compiled []byte, resources scales) {
	c.t.Helper()
	c.complete(compiled, resources)
	c.reg.Publish(c.t, manifests.Publication{Project: id, Environment: "prod", Revision: 1, Compiled: compiled})
	c.deployed(id, true, resources)
}

// deployed is what the test made of a project's prod: placed here or nowhere, and the
// resources of it placed here.
func (c *cloud) deployed(id string, here bool, resources scales) {
	c.deployments[id+"/prod"] = &deployment{here: here, resources: resources}
}

// place publishes compiled as a revision of a project's prod placed in the region,
// with the resources of it the test places there, and withdraw as one placed
// nowhere.
func (c *cloud) place(id string, revision uint64, compiled []byte, resources scales) {
	c.t.Helper()
	c.complete(compiled, resources)
	c.publishViews(id, revision, compiled, []manifests.View{{Destination: tcc.DefaultRegion, Compiled: compiled}})
	c.deployed(id, true, resources)
}

func (c *cloud) withdraw(id string, revision uint64, compiled []byte) {
	c.t.Helper()
	c.publishViews(id, revision, compiled, []manifests.View{})
	c.deployed(id, false, nil)
}

func (c *cloud) publishViews(id string, revision uint64, compiled []byte, views []manifests.View) {
	c.t.Helper()
	c.reg.Publish(c.t, manifests.Publication{Project: id, Environment: "prod", Revision: revision, Compiled: compiled, Views: views})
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

// oneGroup is whether every node keeps placement's database in one raft group,
// each naming the same members and every node among them. Nodes started one after
// another can each form a group of their own, each leading it, until the groups
// merge; until then a term names no one group and a write may wait out the merge.
func (c *cloud) oneGroup() bool {
	var first []string
	for i, p := range c.places {
		held, err := p.db.Group().Members()
		if err != nil {
			return false
		}
		ids := make([]string, 0, len(held))
		for _, m := range held {
			ids = append(ids, m.ID.String())
		}
		slices.Sort(ids)
		if i == 0 {
			first = ids
		}
		if !slices.Equal(ids, first) {
			return false
		}
	}
	for _, n := range c.nodes {
		if !slices.Contains(first, n.ID().String()) {
			return false
		}
	}
	return true
}

// term is the raft term of placement's group on the node at i, as the group answers
// from on raft's own protocol, and whether it answered.
func (c *cloud) term(from *servicetest.Instance, i int) (uint64, bool) {
	c.t.Helper()
	conn, err := rpc.NewClient(from.Host(), c.nodes[i].ID(), protocol.ID(raft.Protocol(client.Descriptor.Name)))
	if err != nil {
		return 0, false
	}
	defer conn.Close()
	res, err := raftv1connect.NewRaftServiceClient(conn.HTTP(), conn.URL(), codec.Option()).
		ClusterInfo(c.t.Context(), connect.NewRequest(&raftv1.ClusterInfoRequest{}))
	if err != nil {
		return 0, false
	}
	return res.Msg.GetTerm(), true
}

// onFollower is what step answered on a node that did not lead placement's group while
// it ran, asked from from, run again until a run is one. Another node shown to lead in
// the term the node was in before the run means the node led in none of that term, as
// a term has at most one leader, and a term only grows. So a term the same after the
// run as before it is a run on a node that never led.
func (c *cloud) onFollower(from *servicetest.Instance, step func(i int) error) error {
	c.t.Helper()
	return c.followed(from, step, false)
}

// throughFollower is onFollower, run again too while the step is Unavailable, which
// placement answers while its leadership moves or its database is busy.
func (c *cloud) throughFollower(from *servicetest.Instance, step func(i int) error) error {
	c.t.Helper()
	return c.followed(from, step, true)
}

func (c *cloud) followed(from *servicetest.Instance, step func(i int) error, retried bool) error {
	c.t.Helper()
	var err error
	require.Eventually(c.t, func() bool {
		for i := range c.places {
			before, ok := c.term(from, i)
			if !ok || !c.ledByAnother(from, i, before) {
				continue
			}
			err = step(i)
			if after, ok := c.term(from, i); !ok || after != before {
				continue
			}
			if !retried || connect.CodeOf(err) != connect.CodeUnavailable {
				return true
			}
		}
		return false
	}, 30*time.Second, 20*time.Millisecond, "no step ran on a node that did not lead")
	return err
}

// ledByAnother is whether a node other than the one at i is shown to lead placement's
// group in term: its term is term both before and after it says it leads.
func (c *cloud) ledByAnother(from *servicetest.Instance, i int, term uint64) bool {
	c.t.Helper()
	for j, p := range c.places {
		if j == i {
			continue
		}
		if before, ok := c.term(from, j); !ok || before != term || !p.db.Group().IsLeader() {
			continue
		}
		if after, ok := c.term(from, j); ok && after == term {
			return true
		}
	}
	return false
}

// outside is a node running nothing, reaching placement by discovery. It waits for
// placement as a node does: a dropped connection makes its discovery doubt a node for
// longer than the moment a test node is given.
func (c *cloud) outside() (resent, *servicetest.Instance) {
	c.t.Helper()
	in := servicetest.New(c.t, c.mn, c.nodes...)
	rpc.SetRetry(in, rpc.Retry{})
	cl := client.New(in.Node)
	c.t.Cleanup(func() { cl.Close() })
	return resent{Client: cl, t: c.t}, in
}

// resent is placement's client as a caller calls it: each call is sent again while
// what it answered is one to send again.
type resent struct {
	*client.Client
	t testing.TB
}

func (r resent) Update(ctx context.Context, service string, rep client.Report) error {
	return rpctest.Sent(r.t, func() error { return r.Client.Update(ctx, service, rep) })
}

func (r resent) Advise(ctx context.Context, service, resource string) ([]client.Candidate, error) {
	return rpctest.Again(r.t, func() ([]client.Candidate, error) { return r.Client.Advise(ctx, service, resource) })
}

func (r resent) Carried(ctx context.Context, service, resource string) ([]client.Candidate, error) {
	return rpctest.Again(r.t, func() ([]client.Candidate, error) { return r.Client.Carried(ctx, service, resource) })
}

func (r resent) Carrying(ctx context.Context, service, resource string, self libp2ppeer.ID) (bool, error) {
	return rpctest.Again(r.t, func() (bool, error) { return r.Client.Carrying(ctx, service, resource, self) })
}

func (r resent) Listeners(ctx context.Context) ([]client.Listener, error) {
	return rpctest.Again(r.t, func() ([]client.Listener, error) { return r.Client.Listeners(ctx) })
}

// provisioned is what Provision answers.
type provisioned struct {
	allowed bool
	reason  string
}

func (r resent) Provision(ctx context.Context, service, resource string) (bool, string, error) {
	p, err := rpctest.Again(r.t, func() (provisioned, error) {
		ok, reason, err := r.Client.Provision(ctx, service, resource)
		return provisioned{ok, reason}, err
	})
	return p.allowed, p.reason, err
}
