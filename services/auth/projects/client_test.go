package projects_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	authmock "github.com/taubyte/tau/services/auth/mock"
	"github.com/taubyte/tau/services/auth/projects"
)

// node is an instance running the mocked auth a test gives it.
type node struct {
	peer.Node
	*service.Served
}

func newNode(t *testing.T, mn *peer.Mocknet) *node {
	t.Helper()
	p := mn.Mock(t.Context())
	t.Cleanup(p.Close)
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	return &node{Node: p, Served: &service.Served{}}
}

// authOn is auth's mocked table, made and started on n.
func authOn(t *testing.T, n *node) *authmock.Auth {
	t.Helper()
	a := authmock.New(n)
	require.NoError(t, a.Start(t.Context()))
	t.Cleanup(func() { a.Close() })
	return a
}

func (n *node) Peer() peer.Node          { return n.Node }
func (*node) Running() []service.Running { return nil }
func (*node) Config(any) error           { return nil }
func (*node) Root() string               { return "" }
func (*node) Cloud() string              { return "projects-test" }
func (*node) Region() string             { return "" }
func (*node) Now() time.Time             { return time.Now() }

var _ service.Host = (*node)(nil)

const (
	shop   = "QmShop"
	config = "github.com/acme/shop"
	alice  = "github.com/1001"
)

// auth on the client's own node is reached over the route the node keeps to itself.
func TestAuthOnTheSameNodeIsReached(t *testing.T) {
	mn := peertest.Net(t)
	n := newNode(t, mn)
	auth := authOn(t, n)
	c := projects.NewClient(n)
	t.Cleanup(func() { c.Close() })

	rec, err := c.LinkProject(t.Context(), projects.Link{Project: shop, Config: config, Claimant: alice})
	require.NoError(t, err)
	held, err := auth.Projects().Project(t.Context(), shop)
	require.NoError(t, err)
	require.Equal(t, rec, held, "the link landed in the table on this node")
}

// remote is a client on one node of the table auth keeps on another.
func remote(t *testing.T, mn *peer.Mocknet) *projects.Client {
	t.Helper()
	far := newNode(t, mn)
	authOn(t, far)

	near := newNode(t, mn)
	servicetest.Meet(t, mn, near, far, projects.Protocol)

	c := projects.NewClient(near)
	t.Cleanup(func() { c.Close() })
	return c
}

func TestAuthOnAnotherNodeIsReachedOverItsProtocol(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	c := remote(t, mn)

	rec, err := c.LinkProject(ctx, projects.Link{Project: shop, Config: config, Code: []string{"github.com/acme/web"}, Claimant: alice})
	require.NoError(t, err)
	require.Equal(t, []string{config, "github.com/acme/web"}, rec.Repositories())

	got, err := c.Project(ctx, shop)
	require.NoError(t, err)
	require.Equal(t, rec, got)
	repo, err := c.Repository(ctx, "github.com/acme/web")
	require.NoError(t, err)
	require.Equal(t, projects.RepositoryRecord{Project: shop, Repository: "github.com/acme/web"}, repo)
	mine, err := c.ProjectsOf(ctx, alice)
	require.NoError(t, err)
	require.Equal(t, []projects.ProjectRecord{rec}, mine)
	all, err := c.ListProjects(ctx)
	require.NoError(t, err)
	require.Equal(t, []projects.ProjectRecord{rec}, all)

	g, err := c.GrantRole(ctx, shop, "bob", projects.RoleBuilder, alice)
	require.NoError(t, err)
	grants, err := c.Grants(ctx, shop)
	require.NoError(t, err)
	require.Equal(t, []projects.Grant{g}, grants)
	role, err := c.RoleOf(ctx, shop, "bob")
	require.NoError(t, err)
	require.Equal(t, projects.RoleBuilder, role)
	require.NoError(t, c.Revoke(ctx, shop, g.ID, alice))
	role, err = c.RoleOf(ctx, shop, "bob")
	require.NoError(t, err)
	require.Equal(t, projects.RoleNone, role)
}

func TestARefusalCrossesTheWireAsItsSentinel(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	c := remote(t, mn)
	_, err := c.LinkProject(ctx, projects.Link{Project: shop, Config: config, Claimant: alice})
	require.NoError(t, err)

	_, err = c.LinkProject(ctx, projects.Link{Project: shop, Config: "github.com/other/config", Claimant: "github.com/2"})
	require.ErrorIs(t, err, projects.ErrProjectClaimed)
	require.ErrorContains(t, err, "already claimed by "+config, "the owner is named")
	_, err = c.LinkProject(ctx, projects.Link{Project: "QmOther", Config: config, Claimant: alice})
	require.ErrorIs(t, err, projects.ErrRepositoryClaimed)
	_, err = c.LinkProject(ctx, projects.Link{Project: shop, Config: config})
	require.ErrorIs(t, err, projects.ErrNoClaimant)
	_, err = c.Project(ctx, "QmNobody")
	require.ErrorIs(t, err, projects.ErrNotLinked)
	_, err = c.Project(ctx, "a/b")
	require.ErrorIs(t, err, projects.ErrSeparator)
	_, err = c.GrantRole(ctx, shop, "bob", "admin", alice)
	require.ErrorIs(t, err, projects.ErrNoRole)
	require.ErrorIs(t, c.Revoke(ctx, shop, "never", alice), projects.ErrNoGrant)
}

func TestNoAuthInReachIsAnError(t *testing.T) {
	mn := peertest.Net(t)
	c := projects.NewClient(newNode(t, mn))
	t.Cleanup(func() { c.Close() })
	_, err := c.Project(t.Context(), shop)
	require.ErrorIs(t, err, service.ErrNoneRuns)
}
