package zone_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/dns/zone"
	manifests "github.com/taubyte/tau/services/manifests/client"
	worker "github.com/taubyte/tau/services/worker/client"
)

// The adapter over maps and counters, including the index answering for an apex whose
// project will not load.

// index is a Hosts double: a name to a deployment, and a record of the walk.
type index struct {
	at    map[string][2]string
	err   error
	asked []string
}

func (i *index) ResolveHost(_ context.Context, fqdn string) (string, string, error) {
	i.asked = append(i.asked, fqdn)
	if i.err != nil {
		return "", "", i.err
	}
	if d, ok := i.at[fqdn]; ok {
		return d[0], d[1], nil
	}
	return "", "", manifests.ErrNoHost
}

// held is a Projects double.
type held struct {
	projects map[string]*specs.Project
	err      error
}

func (h *held) At(_ context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	if h.err != nil {
		return nil, manifests.Pointer{}, h.err
	}
	p, ok := h.projects[at.Project+"/"+at.Environment]
	if !ok {
		return nil, manifests.Pointer{}, errors.New("not deployed here")
	}
	return p, manifests.Pointer{}, nil
}

// workers is a Lookups double: the worker a resolver is asked on.
type workers struct {
	answer  *invoke.Resolution
	err     error
	targets []worker.Callee
	asked   []invoke.Question
}

func (w *workers) Lookup(_ context.Context, at worker.Callee, q invoke.Question) (*invoke.Resolution, error) {
	w.targets = append(w.targets, at)
	w.asked = append(w.asked, q)
	return w.answer, w.err
}

// projectWith is a project holding a zone at apex, its own lines extra written
// beside the fqdn, compiled by tcc as a build compiles it and read through the real
// reader — so a renamed attribute fails here rather than passing against a struct
// this test filled in itself. Its resolvers are warren at the root and in
// /billing/dns, and its proxy pgwire forwards to a service.
func projectWith(t *testing.T, apex, extra string) *specs.Project {
	t.Helper()

	const projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	resolver := "implements: dns-resolver\nexecution:\n    call: resolve\n    timeout: 1s\n    memory: 8MB\n"
	docs := map[string]string{
		"/project.yaml":                                             "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/zone/own.yaml":                                            "fqdn: " + apex + "\n" + extra,
		"/package/warren-code.yaml":                                 "wasm: {}\n",
		"/function/warren.yaml":                                     "package: warren-code\n" + resolver,
		"/namespace/billing/meta.yaml":                              "name: billing\n",
		"/namespace/billing/namespace/dns/meta.yaml":                "name: dns\n",
		"/namespace/billing/namespace/dns/package/warren-code.yaml": "wasm: {}\n",
		"/namespace/billing/namespace/dns/function/warren.yaml":     "package: warren-code\n" + resolver,
		"/package/image.yaml":                                       "oci: {}\nsource:\n    image: ghcr.io/acme/postgres:16\n",
		"/service/db.yaml":                                          "package: image\nports:\n    pg:\n        number: 5432\nexecution:\n    memory: 64MB\nscale:\n    min: 1\n    max: 1\n",
		"/proxy/pgwire.yaml":                                        "forward:\n    service:\n        name: db\n        port: pg\n",
	}
	fs := fsys.NewMem()
	for path, doc := range docs {
		if path != "/project.yaml" {
			doc = "id: " + uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() + "\n" + doc
		}
		require.NoError(t, fs.WriteFile(path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	raw, err := specs.Encode(mapped)
	require.NoError(t, err)

	p, err := specs.Load(raw)
	require.NoError(t, err)
	require.NotEmpty(t, p.Zones(), "the fixture declares a zone and the reader found none")
	return p
}

func zoning(t *testing.T, apex string, extra ...string) (*index, *held) {
	t.Helper()
	return &index{at: map[string][2]string{apex: {"shop", "prod"}}},
		&held{projects: map[string]*specs.Project{"shop/prod": projectWith(t, apex, strings.Join(extra, ""))}}
}

// covering is the zone z finds covering name, which must be one.
func covering(t *testing.T, z *zone.Zones, name string) *zone.Covered {
	t.Helper()
	c, err := z.Covering(t.Context(), name)
	require.NoError(t, err)
	require.NotNil(t, c, "no zone covers %s", name)
	return c
}

func TestTheAdapterNeedsAnIndexProjectsAndWorkers(t *testing.T) {
	i, h := zoning(t, "example.com")

	_, err := zone.New(nil, h, &workers{})
	require.ErrorContains(t, err, "no host index")

	_, err = zone.New(i, nil, &workers{})
	require.ErrorContains(t, err, "no projects")

	_, err = zone.New(i, h, nil)
	require.ErrorContains(t, err, "no worker to ask")

	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)
	require.NotNil(t, z)
}

func TestTheWalkTriesTheNameThenItsParents(t *testing.T) {
	i, h := zoning(t, "example.com")
	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c := covering(t, z, "mail.shop.example.com")
	require.Equal(t, "example.com", c.Zone.Fqdn)
	require.Empty(t, c.Zone.Records)

	require.Equal(t, []string{"mail.shop.example.com", "shop.example.com", "example.com"}, i.asked,
		"most specific first, and it stopped at the one that answered")
}

func TestTheWalkStopsAtTwoLabels(t *testing.T) {
	i, h := zoning(t, "example.com")
	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c, err := z.Covering(t.Context(), "nothing.invalid")
	require.NoError(t, err)
	require.Nil(t, c)
	require.Equal(t, []string{"nothing.invalid"}, i.asked,
		"a two-label name is asked whole and its last label is never asked alone -- "+
			"that is what stopping at two labels means")

	i.asked = nil
	c, err = z.Covering(t.Context(), "com")
	require.NoError(t, err)
	require.Nil(t, c)
	require.Empty(t, i.asked, "a single label is not walked at all")
}

func TestAnUnreadableProjectStopsTheWalk(t *testing.T) {
	i, h := zoning(t, "example.com")
	h.err = errors.New("register unreachable")

	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	_, err = z.Covering(t.Context(), "www.example.com")
	require.ErrorContains(t, err, "register unreachable")
	require.ErrorContains(t, err, "example.com", "and which apex it was reading for")
}

// An index that cannot be asked says nothing about the name, so the walk stops there
// rather than reading it as nobody's.
func TestAnIndexThatCannotBeAskedStopsTheWalk(t *testing.T) {
	i, h := zoning(t, "example.com")
	i.err = errors.New("manifests unreachable")

	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c, err := z.Covering(t.Context(), "www.example.com")
	require.ErrorContains(t, err, "manifests unreachable")
	require.ErrorContains(t, err, "www.example.com")
	require.Nil(t, c)
	require.Equal(t, []string{"www.example.com"}, i.asked)
}

func TestAnIndexedNameThatIsNotAZoneKeepsWalking(t *testing.T) {
	i, h := zoning(t, "example.com")
	i.at["shop.example.com"] = [2]string{"shop", "prod"}

	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	require.Equal(t, "example.com", covering(t, z, "shop.example.com").Zone.Fqdn, "the zone above answered, not the resource's name")
	require.Equal(t, []string{"shop.example.com", "example.com"}, i.asked)
}

func TestANameNoZoneCoversAnswersNothing(t *testing.T) {
	i, h := zoning(t, "example.com")
	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c, err := z.Covering(t.Context(), "www.elsewhere.net")
	require.NoError(t, err)
	require.Nil(t, c)
}

func TestRecordsComeOffTheZoneThatCoversTheName(t *testing.T) {
	i, h := zoning(t, "example.com", "records:\n    - \"@ 3600 IN MX 10 mail.example.com.\"\n    - \"www 300 IN A 1.2.3.4\"\n")
	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c := covering(t, z, "www.example.com")
	require.Equal(t, "example.com", c.Zone.Fqdn)
	require.Equal(t, []string{"@ 3600 IN MX 10 mail.example.com.", "www 300 IN A 1.2.3.4"}, c.Zone.Records)
}

// A name a zone points at a resource is the deployment's, and so is every name above
// it inside the zone; a generated name is never the zone's.
func TestTheNamesAZoneInjectsAreItsOwn(t *testing.T) {
	i, h := zoning(t, "example.com", "inject:\n    - name: db.eu\n      to:\n          proxy: pgwire\n")
	z, err := zone.New(i, h, &workers{})
	require.NoError(t, err)

	c := covering(t, z, "DB.eu.example.com.")
	injected := c.Injected("DB.eu.example.com.")
	require.Len(t, injected, 1)
	require.Equal(t, specs.KindProxy, injected[0].Kind)
	require.Equal(t, "pgwire", injected[0].Name)
	require.Empty(t, c.Injected("eu.example.com"), "nothing is pointed at the name above it")
	require.Empty(t, c.Injected("pgwire"), "a generated name is not one the zone injects")

	require.True(t, c.Below("EU.example.com."), "a name above an injected one is a node of the zone")
	require.True(t, c.Below("example.com"))
	require.False(t, c.Below("db.eu.example.com"), "nothing is injected below the injected name itself")
	require.False(t, c.Below("u.example.com"), "a suffix of a label is not a parent")
}

func TestTheResolverIsAskedOnAWorkerAsAnyOtherFunction(t *testing.T) {
	i, h := zoning(t, "example.com", "resolver: /billing/dns/warren\n")
	w := &workers{answer: &invoke.Resolution{Exists: true, Records: []string{"geo 60 IN A 203.0.113.9"}}}

	z, err := zone.New(i, h, w)
	require.NoError(t, err)

	got, err := z.Resolve(t.Context(), covering(t, z, "geo.example.com."), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.NoError(t, err)
	require.Equal(t, []string{"geo 60 IN A 203.0.113.9"}, got.Records)

	// The handle is the resolver's own id, so a worker holding an instance of it is
	// asked first.
	warren := uuid.NewSHA1(uuid.NameSpaceURL, []byte("/namespace/billing/namespace/dns/function/warren.yaml")).String()
	require.Equal(t, []worker.Callee{{
		Address: worker.Target{
			Project: "shop", Environment: "prod",
			Scope: []string{"billing", "dns"},
			Kind:  "function", Name: "warren",
		},
		Handle: specs.Handle("shop", "prod", warren),
	}}, w.targets, "its own deployment, its own scope, and a function like any other")
	require.Equal(t, "geo.example.com.", w.asked[0].Name)
}

func TestNobodyIsAskedWhenTheZoneNamesNoResolver(t *testing.T) {
	i, h := zoning(t, "example.com")
	w := &workers{}
	z, err := zone.New(i, h, w)
	require.NoError(t, err)

	got, err := z.Resolve(t.Context(), covering(t, z, "geo.example.com."), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Empty(t, w.asked, "and no worker was troubled")
}

func TestAResolverThatFailedIsReportedAndNotSwallowed(t *testing.T) {
	i, h := zoning(t, "example.com", "resolver: warren\n")
	w := &workers{err: errors.New("no worker took it")}

	z, err := zone.New(i, h, w)
	require.NoError(t, err)

	_, err = z.Resolve(t.Context(), covering(t, z, "geo.example.com."), invoke.Question{Name: "geo.example.com.", Type: "A"})
	require.ErrorContains(t, err, "no worker took it",
		"the server decides what a failure means -- this reports it")
	require.ErrorContains(t, err, "warren", "named, so an operator knows which one")
	require.ErrorContains(t, err, "example.com", "and for which zone")
}
