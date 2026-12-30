package cm

import (
	"regexp"
	"testing"

	"connectrpc.com/connect"
	"github.com/samyfodil/musql/boost"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

func (f *fleet) generated(t *testing.T) *cmclient.Generated {
	t.Helper()
	g := cmclient.New(f.node(t)).Generated()
	t.Cleanup(func() { g.Close() })
	f.connect(t)
	return g
}

func (f *fleet) srv(t *testing.T) *cmclient.Srv {
	t.Helper()
	g := cmclient.New(f.node(t)).Srv()
	t.Cleanup(func() { g.Close() })
	f.connect(t)
	return g
}

// scripted hands out its labels in order, then the last one again.
type scripted struct{ labels []string }

func (d *scripted) Label() string {
	label := d.labels[0]
	if len(d.labels) > 1 {
		d.labels = d.labels[1:]
	}
	return label
}

var aLabel = regexp.MustCompile(`^[a-z2-7]{8}$`)

const proxyID = "6f1c2a4e-9b3d-4c8e-a1f7-2d5b8e0c3a91"

func generatedKey(project, environment, shadow string) []any {
	return []any{project, environment, shadow}
}

// A drawn label is base32 and holds a digit, so it is never a service's name.
func TestADrawnLabelIsNeverAServicesName(t *testing.T) {
	for range 200 {
		label := randomLabels{}.Label()
		require.Regexp(t, aLabel, label)
		require.Regexp(t, `[2-7]`, label)
	}
}

// A deployment's generated domain is drawn on the first ask and is the same on every
// ask after, through any cm node; each environment and each shadow has its own.
func TestADeploymentKeepsTheDomainItWasGiven(t *testing.T) {
	f := newFleet(t, 2, false)
	g := f.generated(t)
	ctx := t.Context()
	prod := &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}
	assign := func(d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
		return rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Assign(ctx, d) })
	}

	_, err := rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Get(ctx, prod) })
	require.ErrorIs(t, err, cmclient.ErrNotAssigned, "a domain before any was assigned")

	first, err := assign(prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetLabel())
	require.Equal(t, first.GetLabel()+"."+zone, first.GetFqdn())

	for _, s := range f.nodes {
		again, err := rpctest.Again(t, func() (*connect.Response[cmv1.GeneratedDomain], error) {
			return generatedHandler{s}.Assign(ctx, connect.NewRequest(prod))
		})
		require.NoError(t, err)
		require.Equal(t, first.GetLabel(), again.Msg.GetLabel(), "a second ask drew another label")
		read, err := rpctest.Again(t, func() (*connect.Response[cmv1.GeneratedDomain], error) {
			return generatedHandler{s}.Get(ctx, connect.NewRequest(prod))
		})
		require.NoError(t, err)
		require.Equal(t, first.GetFqdn(), read.Msg.GetFqdn())
	}

	labels := map[string]string{first.GetLabel(): "prod"}
	for _, d := range []*cmv1.DeploymentRef{
		{Project: projectID, Environment: "staging"},
		{Project: projectID, Environment: "prod", Shadow: "canary"},
		{Project: otherID, Environment: "prod"},
	} {
		got, err := assign(d)
		require.NoError(t, err)
		require.NotContains(t, labels, got.GetLabel(), "two deployments share a label")
		labels[got.GetLabel()] = d.String()
	}
}

// A proxy's SRV id is drawn on the first ask and kept, through any cm node; the same
// proxy in another deployment, and another proxy, each have their own.
func TestAProxyKeepsTheSrvIDItWasGiven(t *testing.T) {
	f := newFleet(t, 2, false)
	g := f.srv(t)
	ctx := t.Context()
	prod := &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}, Resource: proxyID}
	assign := func(r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
		return rpctest.Again(t, func() (*cmv1.SrvName, error) { return g.Assign(ctx, r) })
	}

	_, err := rpctest.Again(t, func() (*cmv1.SrvName, error) { return g.Get(ctx, prod) })
	require.ErrorIs(t, err, cmclient.ErrNotAssigned, "an id before any was assigned")

	first, err := assign(prod)
	require.NoError(t, err)
	require.Regexp(t, aLabel, first.GetId())
	require.Empty(t, first.GetFqdn(), "a cm told no services zone names no SRV name")

	for _, s := range f.nodes {
		again, err := rpctest.Again(t, func() (*connect.Response[cmv1.SrvName], error) {
			return srvHandler{s}.Assign(ctx, connect.NewRequest(prod))
		})
		require.NoError(t, err)
		require.Equal(t, first.GetId(), again.Msg.GetId(), "a second ask drew another id")
		read, err := rpctest.Again(t, func() (*connect.Response[cmv1.SrvName], error) {
			return srvHandler{s}.Get(ctx, connect.NewRequest(prod))
		})
		require.NoError(t, err)
		require.Equal(t, first.GetId(), read.Msg.GetId())
	}

	ids := map[string]string{first.GetId(): "prod"}
	for _, r := range []*cmv1.ResourceRef{
		{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "staging"}, Resource: proxyID},
		{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "prod", Shadow: "canary"}, Resource: proxyID},
		{Deployment: &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}, Resource: otherID},
	} {
		got, err := assign(r)
		require.NoError(t, err)
		require.NotContains(t, ids, got.GetId(), "two proxies share an id")
		ids[got.GetId()] = r.String()
	}
}

// An SRV id's name is <id>.srv under the cloud's services zone.
func TestAnSrvIDIsNamedUnderTheServicesZone(t *testing.T) {
	s := &Store{cfg: cmclient.CertificateConfig{Zone: "g.example.io", Services: "tau.example.io"}}
	require.Equal(t, &cmv1.SrvName{Id: "k3x9q2mf", Fqdn: "k3x9q2mf.srv.tau.example.io"}, s.srvOf("k3x9q2mf"))
}

// A label another key holds is never drawn for a second one, and a cm that draws
// only held labels refuses rather than share one. Each table draws on its own.
func TestALabelIsNeverGivenTwice(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	ctx := t.Context()

	s.labels = &scripted{labels: []string{"aaaaaaaa", "aaaaaaaa", "bbbbbbbb"}}
	first, err := s.draw(ctx, generatedLabels, generatedKey(projectID, "prod", ""))
	require.NoError(t, err)
	require.Equal(t, "aaaaaaaa", first)
	second, err := s.draw(ctx, generatedLabels, generatedKey(projectID, "staging", ""))
	require.NoError(t, err)
	require.Equal(t, "bbbbbbbb", second, "a held label was drawn again")

	s.labels = &scripted{labels: []string{"aaaaaaaa"}}
	id, err := s.draw(ctx, srvIDs, []any{projectID, "prod", "", proxyID})
	require.NoError(t, err)
	require.Equal(t, "aaaaaaaa", id, "an SRV id is not a generated label")
	_, err = s.draw(ctx, generatedLabels, generatedKey(otherID, "prod", ""))
	require.ErrorIs(t, err, errNoFreeLabel)
	_, err = generatedHandler{s}.Assign(ctx, connect.NewRequest(&cmv1.DeploymentRef{Project: otherID, Environment: "prod"}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = srvHandler{s}.Assign(ctx, connect.NewRequest(&cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: otherID, Environment: "prod"}, Resource: proxyID}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// A deployment is a project's id and a named environment, and its resource an id.
func TestWhatADeploymentRefuses(t *testing.T) {
	f := newFleet(t, 1, false)
	g, srv := f.generated(t), f.srv(t)
	for _, d := range []*cmv1.DeploymentRef{
		{Project: "not-an-id", Environment: "prod"},
		{Project: projectID},
		{Environment: "prod"},
	} {
		_, err := rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Assign(t.Context(), d) })
		require.ErrorIs(t, err, cmclient.ErrBadDeployment, d.String())
		_, err = rpctest.Again(t, func() (*cmv1.GeneratedDomain, error) { return g.Get(t.Context(), d) })
		require.ErrorIs(t, err, cmclient.ErrBadDeployment, d.String())
		_, err = rpctest.Again(t, func() (*cmv1.SrvName, error) {
			return srv.Assign(t.Context(), &cmv1.ResourceRef{Deployment: d, Resource: proxyID})
		})
		require.ErrorIs(t, err, cmclient.ErrBadDeployment, d.String())
	}
	prod := &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}
	for _, resource := range []string{"", "raw", "00000000-0000-0000-0000-000000000000"} {
		r := &cmv1.ResourceRef{Deployment: prod, Resource: resource}
		_, err := rpctest.Again(t, func() (*cmv1.SrvName, error) { return srv.Assign(t.Context(), r) })
		require.ErrorIs(t, err, cmclient.ErrBadDeployment, resource)
		_, err = rpctest.Again(t, func() (*cmv1.SrvName, error) { return srv.Get(t.Context(), r) })
		require.ErrorIs(t, err, cmclient.ErrBadDeployment, resource)
	}
}

// A database made before a table was added gains it on the next write, and reads
// nothing until it has.
func TestADatabaseGainsTheTablesItLacks(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	ctx := t.Context()
	newest := schema[len(schema)-1]
	require.Equal(t, srvIDs.table, newest.name)
	require.NoError(t, s.db.Write(ctx, func(tx *boost.Tx) ([]string, error) {
		for _, tb := range schema[:len(schema)-1] {
			if _, err := tx.Exec(ctx, tb.create()); err != nil {
				return nil, err
			}
		}
		_, err := tx.Exec(ctx, "DROP TABLE IF EXISTS "+newest.name)
		return nil, err
	}))
	s.made.Store(false)

	ok, err := s.ready(ctx)
	require.NoError(t, err)
	require.False(t, ok, "a database lacking a table is ready")
	key := []any{projectID, "prod", "", proxyID}
	_, err = s.labelOf(ctx, srvIDs, key)
	require.ErrorIs(t, err, cmclient.ErrNotAssigned)

	id, err := s.draw(ctx, srvIDs, key)
	require.NoError(t, err)
	got, err := s.labelOf(ctx, srvIDs, key)
	require.NoError(t, err)
	require.Equal(t, id, got)
}

// Assign on a node that does not lead cm's database is drawn by the one that does.
func TestAFollowerHandsAnAssignToTheLeader(t *testing.T) {
	f := newFleet(t, 2, false)
	follower := f.nodes[1]
	ref := &cmv1.DeploymentRef{Project: projectID, Environment: "prod"}
	_, err := follower.draw(t.Context(), generatedLabels, generatedKey(projectID, "prod", ""))
	require.ErrorIs(t, err, errNotLeader)

	res, err := rpctest.Again(t, func() (*connect.Response[cmv1.GeneratedDomain], error) {
		return generatedHandler{follower}.Assign(t.Context(), connect.NewRequest(ref))
	})
	require.NoError(t, err)
	held, err := f.nodes[0].labelOf(t.Context(), generatedLabels, generatedKey(projectID, "prod", ""))
	require.NoError(t, err)
	require.Equal(t, held, res.Msg.GetLabel())

	proxy := &cmv1.ResourceRef{Deployment: ref, Resource: proxyID}
	srv, err := rpctest.Again(t, func() (*connect.Response[cmv1.SrvName], error) {
		return srvHandler{follower}.Assign(t.Context(), connect.NewRequest(proxy))
	})
	require.NoError(t, err)
	held, err = f.nodes[0].labelOf(t.Context(), srvIDs, []any{projectID, "prod", "", proxyID})
	require.NoError(t, err)
	require.Equal(t, held, srv.Msg.GetId())
}
