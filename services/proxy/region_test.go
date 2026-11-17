package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/manifests"
)

// assigning is the deployments placed in a proxy's region, or why they cannot be
// listed.
type assigning struct {
	deployments []manifests.Assignment
	err         error
}

func (a assigning) Assigned(context.Context) ([]manifests.Assignment, error) {
	return a.deployments, a.err
}

// compiledProjects is the compiled project of each deployment that can be read.
type compiledProjects map[manifests.Deployment]*specs.Project

func (c compiledProjects) At(_ context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	p, ok := c[at]
	if !ok {
		return nil, manifests.Pointer{}, errors.New("unreadable")
	}
	return p, manifests.Pointer{}, nil
}

// namespaced is a project compiled by tcc with a proxy at its root and another in a
// namespace.
func namespaced(t *testing.T) *specs.Project {
	t.Helper()
	docs := map[string]string{
		"/project.yaml":                    "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/zone/example_com.yaml":           "id: b3189863-5e79-4425-8464-a8b059d9cf74\nfqdn: example.com\n",
		"/package/whoami_code.yaml":        "id: 7a31792b-97f2-4aaf-8439-0d3f1ba48c9a\ntype: oci\nsource:\n    image: traefik/whoami\n",
		"/service/whoami.yaml":             "id: 6f7ee141-7543-4b04-a324-edfd22b43e07\npackage:\n    name: whoami_code\nports:\n    http:\n        number: 80\nexecution:\n    memory: 64MB\nscale:\n    min: 1\n    max: 1\n",
		"/proxy/raw.yaml":                  "id: 6042a9d3-158c-4c7b-b755-596d201fd3d0\nhost:\n    zone:\n        in:\n            name: example_com\n        name: raw\nservice: http\nforward:\n    service:\n        name: whoami\n        port: http\n",
		"/namespace/inner/meta.yaml":       "id: 2f0c6a51-8d3e-4b7a-9c14-5e6f7a8b9c0d\nname: inner\n",
		"/namespace/inner/proxy/deep.yaml": "id: 9a1b2c3d-4e5f-4a6b-8c7d-0e1f2a3b4c5d\nhost:\n    zone:\n        in:\n            name: example_com\n        name: deep\nservice: http\nforward:\n    service:\n        name: whoami\n        port: http\n",
	}
	fs := afero.NewMemMapFs()
	for path, doc := range docs {
		require.NoError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	compiled, err := json.Marshal(obj.Flat())
	require.NoError(t, err)
	proj, err := specs.Load(compiled)
	require.NoError(t, err)
	return proj
}

// A region's proxies are every proxy resource its deployments declare, in every
// namespace; a deployment whose project cannot be read is named, so a sweep leaves its
// proxies as they are, and a region that cannot be listed is an error.
func TestARegionListsEveryProxyItsDeploymentsDeclare(t *testing.T) {
	shop := manifests.Deployment{Project: "shop", Environment: "prod"}
	gone := manifests.Deployment{Project: "gone", Environment: "prod"}
	r := region{
		assigned: assigning{deployments: []manifests.Assignment{{Project: "gone", Environment: "prod"}, {Project: "shop", Environment: "prod"}}},
		projects: compiledProjects{shop: namespaced(t)},
	}

	held, err := r.Proxies(t.Context())
	require.NoError(t, err)
	require.Equal(t, []Bind{
		{Project: "shop", Environment: "prod", Scope: []string{"inner"}, Name: "deep"},
		{Project: "shop", Environment: "prod", Name: "raw"},
	}, held.Binds)
	require.Equal(t, map[manifests.Deployment]bool{gone: true}, held.Unread)

	_, err = region{assigned: assigning{err: errors.New("manifests unreachable")}}.Proxies(t.Context())
	require.ErrorContains(t, err, "manifests unreachable")
}

// listing is a region's proxies as a sweep reads them, changed by the test.
type listing struct {
	mu   sync.Mutex
	held Held
	err  error
}

func (l *listing) Proxies(context.Context) (Held, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.held, l.err
}

func (l *listing) set(held Held, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.held, l.err = held, err
}

// A sweep stops a proxy it started only when its deployment is read and no longer
// declares it: not when the region cannot be listed, which it says once per failure,
// nor while the deployment's project cannot be read. A listener its caller handed in
// is the caller's.
func TestASweepStopsOnlyWhatItHasRead(t *testing.T) {
	l := &listing{}
	said := &warnings{}
	s := &Service{warn: said.add}
	s.assemble(Config{}, parts{deployments: l})
	t.Cleanup(func() { s.Close() })

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, s.accept(t.Context(), lis, Socket{}, limits{}, pgwire(), true))
	key := pgwire().Key()

	handed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	own := Bind{Project: projectID, Environment: "prod", Name: "handed"}
	require.NoError(t, s.Accept(t.Context(), handed, own))

	l.set(Held{}, errors.New("manifests unreachable"))
	require.Zero(t, s.Sweep(t.Context()))
	require.Zero(t, s.Sweep(t.Context()))
	require.True(t, s.holds(key), "a region it cannot list stops nothing")
	require.Equal(t, 1, said.len(), "and is said once")
	require.Contains(t, said.first(), "manifests unreachable")

	l.set(Held{Unread: map[manifests.Deployment]bool{pgwire().at(): true}}, nil)
	require.Zero(t, s.Sweep(t.Context()))
	require.True(t, s.holds(key), "nor a deployment whose project it cannot read")

	l.set(Held{}, errors.New("manifests unreachable"))
	s.Sweep(t.Context())
	require.Equal(t, 2, said.len(), "a failure after a listing is said again")

	l.set(Held{}, nil)
	s.Sweep(t.Context())
	require.False(t, s.holds(key), "a deployment that no longer declares it stops it")
	require.True(t, s.holds(own.Key()), "and one its caller handed in stays")
}
