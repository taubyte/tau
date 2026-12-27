package deploy_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/builder/artifact"
	builderclient "github.com/taubyte/tau/services/builder/client"
	"github.com/taubyte/tau/services/builder/deploy"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
)

const (
	basicFixture = "../../../pkg/tcc/taubyte/v2/fixtures/basic"
	envsFixture  = "../../../pkg/tcc/taubyte/v2/fixtures/environments"
)

// testLabel is the generated label labels gives every deployment.
const testLabel = "k3x9q2mf"

// labels answers the one question a deploy asks of cm, and keeps each deployment it
// was asked for, as "project/environment".
type labels struct {
	err   error
	asked []string
}

func (l *labels) Assign(_ context.Context, d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
	l.asked = append(l.asked, d.GetProject()+"/"+d.GetEnvironment())
	if l.err != nil {
		return nil, l.err
	}
	return &cmv1.GeneratedDomain{Label: testLabel}, nil
}

// testSrv is the SRV id srvIDs gives every proxy.
const testSrv = "s7v2k4qa"

// srvIDs answers the SRV id a deploy asks of cm for each proxy, and keeps each it
// was asked for, as "project/environment/resource".
type srvIDs struct {
	err   error
	asked []string
}

func (s *srvIDs) Assign(_ context.Context, r *cmv1.ResourceRef) (*cmv1.SrvName, error) {
	d := r.GetDeployment()
	s.asked = append(s.asked, d.GetProject()+"/"+d.GetEnvironment()+"/"+r.GetResource())
	if s.err != nil {
		return nil, s.err
	}
	return &cmv1.SrvName{Id: testSrv, Fqdn: testSrv + ".srv.tau.acme.example"}, nil
}

// domains proves the zones it holds, for any project, and counts the asks.
type domains struct {
	proven map[string]bool
	asked  int
}

func (d *domains) Prove(_ context.Context, _, fqdn string) error {
	d.asked++
	if d.proven[fqdn] {
		return nil
	}
	return errors.New("no TXT record")
}

func provenAll() *domains {
	return &domains{proven: map[string]bool{"example.com": true, "moved.example": true}}
}

// checkout hands over a fixture instead of cloning. The clone is tested
// separately, against a real repository; what this stands in for is the network.
type checkout struct {
	dir      string
	err      error
	released bool
}

func (c *checkout) Checkout(context.Context, string, string, string, string) (string, func(), error) {
	if c.err != nil {
		return "", nil, c.err
	}
	return c.dir, func() { c.released = true }, nil
}

// out collects the build log a developer watches, and what each environment
// compiled, which plm publishes once the run succeeds.
type out struct {
	strings.Builder
	environment string
	deployed    map[string]manifests.Publication
	refuse      error
}

func (o *out) Asset(context.Context, string, registry.Limits, io.Reader) error { return nil }
func (o *out) Tree(context.Context, string, registry.Limits, io.Reader) error  { return nil }

func (o *out) Critical(ctx context.Context, _ string, step func(context.Context) error) error {
	return step(ctx)
}

func (o *out) Deploy(p manifests.Publication) error {
	if o.refuse != nil {
		return o.refuse
	}
	if _, twice := o.deployed[o.environment]; twice {
		return fmt.Errorf("%s compiled twice in one run", o.environment)
	}
	if o.deployed == nil {
		o.deployed = map[string]manifests.Publication{}
	}
	o.deployed[o.environment] = p
	return nil
}

// compiledProject is the project a run handed over for one environment.
func (o *out) compiledProject(t *testing.T, environment string) *specs.Project {
	t.Helper()
	d, ok := o.deployed[environment]
	require.True(t, ok, "%s compiled nothing: %s", environment, o.String())
	p, err := specs.Load(d.Compiled)
	require.NoError(t, err)
	return p
}

// fixture copies a config tree onto disk, because that is what a checkout hands
// back — a directory on this machine, for the same reason a build needs one.
func fixture(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	copyInto(t, src, dst)
	return dst
}

func copyInto(t *testing.T, src, dst string) {
	t.Helper()
	require.NoError(t, filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		target := filepath.Join(dst, strings.TrimPrefix(path, src))
		if info.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	}))
}

// shopID is the id the basic fixture's project was issued when its repository was
// linked: the work a push becomes names it, and the compile is given it.
const shopID = "09b83a85-a957-8020-b4be-3f4bc085572b"

// envsID is the id the envs fixture's project was issued.
const envsID = "8d549006-918a-8c67-b9d7-597d6b1375f6"

func envsWork() builderclient.Work {
	w := work()
	w.ProjectID = envsID
	return w
}

// pushed is a push as build runs it: the plan, then one job per environment
// it names, each told its own.
func pushed(ctx context.Context, d *deploy.Deploy, w builderclient.Work, o *out) error {
	environments, err := d.Plan(ctx, w, o)
	if err != nil {
		return err
	}
	for _, environment := range environments {
		w.Environment, o.environment = environment, environment
		if err := d.Run(ctx, w, o); err != nil {
			return err
		}
	}
	return nil
}

func work() builderclient.Work {
	return builderclient.Work{
		JobID:         "job",
		RepositoryKey: "github.com/acme/shop-config",
		Ref:           "refs/heads/main",
		CommitSHA:     "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c",
		ProjectID:     shopID,
		Attempt:       1,
		Configures:    true,
	}
}

func builder(t *testing.T, c *checkout, opts ...deploy.Option) *deploy.Deploy {
	t.Helper()

	base := []deploy.Option{
		deploy.WithGenerated(&labels{}),
		deploy.WithSrv(&srvIDs{}),
		deploy.WithCheckout(c),
		// The fixture is written for a cloud with region-1 and region-2; these deploys are region-1.
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithDomains(provenAll()),
	}
	d, err := deploy.New(append(base, opts...)...)
	require.NoError(t, err)
	return d
}

func TestAPushHandsOverWhatItCompiled(t *testing.T) {
	c := &checkout{dir: fixture(t, basicFixture)}

	var log out
	require.NoError(t, pushed(t.Context(), builder(t, c), work(), &log))

	require.Equal(t, shopID, log.compiledProject(t, "prod").ID())
	d := log.deployed["prod"]
	require.Empty(t, d.Project+d.Environment, "the job's project and environment are plm's to set")
	require.Zero(t, d.Revision, "and so is the revision, read from what the environment runs")

	// The developer watching sees which deployments the branch fed and what
	// each one would answer on.
	require.Contains(t, log.String(), "main feeds "+"prod")
	require.Contains(t, log.String(), "prod compiled to "+string(manifests.IDOf(d.Compiled)))

	// The clone is released whatever happened.
	require.True(t, c.released)
}

func TestTheBranchDecidesTheDeployments(t *testing.T) {
	c := &checkout{dir: fixture(t, envsFixture)}

	var log out
	require.NoError(t, pushed(t.Context(), builder(t, c), envsWork(), &log))
	require.ElementsMatch(t, []string{"production", "ab", "preview"}, slices.Collect(maps.Keys(log.deployed)),
		"release/* is staging's, and main is not")

	// A release branch feeds staging, and every branch is a preview.
	w := envsWork()
	w.Ref = "refs/heads/release/1.4"
	var release out
	require.NoError(t, pushed(t.Context(), builder(t, c), w, &release))
	require.ElementsMatch(t, []string{"staging", "preview"}, slices.Collect(maps.Keys(release.deployed)))
}

func TestEachDeploymentIsItsOwnObject(t *testing.T) {
	dir := fixture(t, envsFixture)

	var log out
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: dir}), envsWork(), &log))

	require.NotEqual(t, manifests.IDOf(log.deployed["production"].Compiled), manifests.IDOf(log.deployed["preview"].Compiled),
		"preview's timeout is 5s and production's is 30s; one object for both would give preview production's numbers")
}

// AN UNCHANGED PUSH COMPILES TO THE SAME OBJECT, which is how plm knows to move no
// pointer.
func TestAnUnchangedPushCompilesToTheSameObject(t *testing.T) {
	c := &checkout{dir: fixture(t, basicFixture)}

	var first, second out
	require.NoError(t, pushed(t.Context(), builder(t, c), work(), &first))
	require.NoError(t, pushed(t.Context(), builder(t, c), work(), &second))
	require.Equal(t, first.deployed, second.deployed)
}

func TestAGeneratedNameNeedsTheCloudsZone(t *testing.T) {
	dir := fixture(t, basicFixture)

	var without out
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: dir}), work(), &without))
	require.Contains(t, without.String(), "<cloud fqdn>")

	var with out
	asked := &labels{}
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: dir},
		deploy.WithCloudFqdn("acme.example"), deploy.WithGenerated(asked)), work(), &with))

	require.Contains(t, with.String(), "acme.example")
	require.NotContains(t, with.String(), "<cloud fqdn>")
	require.Equal(t, []string{shopID + "/prod"}, asked.asked, "cm is asked for the deployment's domain")

	// And the completed name — the label under the deployment's and the region it is
	// placed in, in the cloud's zone — is what the deployment answers on, which
	// manifests claims for it.
	compiled, err := deploy.Compiled(shopID, dir, "main")
	require.NoError(t, err)
	var label string
	for _, h := range compiled["prod"].Hosts() {
		if h.Generated && h.Name == "storefront" {
			label = h.Fqdn
		}
	}
	require.Len(t, label, schema.GeneratedLabelLength)
	name := label + "." + testLabel + ".region-1.acme.example"

	require.Contains(t, with.deployed["prod"].Hosts, name, "%s", with.String())
	require.NotContains(t, without.deployed["prod"].Hosts, name)
}

// Each proxy is given its SRV id before anything is published, and the deploy says
// where its SRV records are; a deploy cm cannot give one fails, and a node with
// nothing to give one refuses a project declaring a proxy.
func TestEachProxyIsGivenItsSrvID(t *testing.T) {
	dir := fixture(t, basicFixture)
	compiled, err := deploy.Compiled(shopID, dir, "main")
	require.NoError(t, err)
	proxies := compiled["prod"].IDs(specs.KindProxy)
	require.NotEmpty(t, proxies, "the fixture declares a proxy")

	var log out
	asked := &srvIDs{}
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: dir}, deploy.WithSrv(asked)), work(), &log))
	want := make([]string, 0, len(proxies))
	for _, id := range proxies {
		want = append(want, shopID+"/prod/"+id)
	}
	require.Equal(t, want, asked.asked)
	require.Contains(t, log.String(), "SRV "+testSrv+".srv.tau.acme.example — proxy /")

	var none out
	err = pushed(t.Context(), builder(t, &checkout{dir: dir}, deploy.WithSrv(&srvIDs{err: errors.New("cm is down")})), work(), &none)
	require.ErrorContains(t, err, "cm is down")
	require.NotErrorIs(t, err, deploy.ErrNotServed, "cm out of reach is not a refusal")
	require.Empty(t, none.deployed, "nothing is published without its proxies' ids")

	d, err := deploy.New(deploy.WithGenerated(&labels{}), deploy.WithCheckout(&checkout{dir: dir}), deploy.WithRegions(schema.WithRegion("region-1")), deploy.WithDomains(provenAll()))
	require.NoError(t, err)
	err = pushed(t.Context(), d, work(), &out{})
	require.ErrorIs(t, err, deploy.ErrNotServed)
	require.ErrorContains(t, err, "SRV id")
}

// A cloud with no regions spells a generated name with no region in it.
func TestAGeneratedNameInACloudWithNoRegionsHasNoRegion(t *testing.T) {
	const gatewayID = "6c30eb10-4634-8310-8e9c-8870a6c02bc2"
	co := &checkout{dir: configDir(t, map[string]string{
		"project.yaml":        viewProject,
		"package/whoami.yaml": "id: e9c3b134-c408-42d5-9948-860c2fa867b4\noci: {}\nsource:\n    image: traefik/whoami@sha256:43a68d10b9dfcfc3ffbfe4dd42100dc9aeaf29b3a5636c856337a5940f1b4f1c\n",
		"service/whoami.yaml": "id: f33f78cd-2b7c-4551-97dc-8964105a2a19\npackage: whoami\nports:\n    http:\n        number: 80\nexecution:\n    memory: 64MB\nscale:\n    min: 0\n    max: 1\n",
		"gateway/front.yaml":  "id: " + gatewayID + "\nroutes:\n    - path: /\n      match: prefix\n      handler:\n          service:\n              name: whoami\n              port: http\n",
	})}
	d, err := deploy.New(
		deploy.WithGenerated(&labels{}),
		deploy.WithCheckout(co),
		deploy.WithDomains(provenAll()),
		deploy.WithCloudFqdn("acme.example"))
	require.NoError(t, err)
	var log out
	require.NoError(t, pushed(t.Context(), d, work(), &log))

	name := schema.GeneratedLabel(gatewayID) + "." + testLabel + ".acme.example"
	require.Equal(t, []string{name}, log.deployed["prod"].Hosts, "%s", log.String())
}

func TestACodeRepositoryIsRefusedByName(t *testing.T) {
	dir := fixture(t, basicFixture)

	w := work()
	w.RepositoryKey, w.Configures = "github.com/acme/shop-code", false

	err := pushed(t.Context(), builder(t, &checkout{dir: dir}), w, &out{})
	require.ErrorIs(t, err, deploy.ErrNotConfiguration)
}

func TestWhatElseItRefuses(t *testing.T) {
	dir := fixture(t, basicFixture)

	// A ref that is neither a branch nor a tag feeds nothing a table can name.
	w := work()
	w.Ref = "refs/pull/1/head"
	err := pushed(t.Context(), builder(t, &checkout{dir: dir}), w, &out{})
	require.ErrorIs(t, err, artifact.ErrNotARef)
	w.Environment = "prod"
	require.ErrorIs(t, builder(t, &checkout{dir: dir}).Run(t.Context(), w, &out{}), artifact.ErrNotARef)

	// A checkout that could not read the repository.
	err = pushed(t.Context(), builder(t, &checkout{err: errors.New("no such ref")}), work(), &out{})
	require.ErrorContains(t, err, "no such ref")
	require.ErrorContains(t, err, "0f1e2d3c", "the commit is named, so a rewritten branch is diagnosable")
}

// A PUSH THAT FEEDS NO ENVIRONMENT BUILDS NOTHING and says so: a branch nothing is
// wired to is the ordinary case of a feature branch, not a failure.
func TestAPushThatFeedsNothingBuildsNothing(t *testing.T) {
	narrow := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(narrow, "project.yaml"), []byte(
		"name: narrow\n"+
			"environments:\n    production:\n        branches: [main]\n"), 0o644))

	w := work()
	w.Ref = "refs/heads/wip"
	o := &out{}
	environments, err := builder(t, &checkout{dir: narrow}).Plan(t.Context(), w, o)
	require.NoError(t, err)
	require.Empty(t, environments)
	require.Contains(t, o.String(), "wip feeds no environment, so nothing is built")
}

// A TAG FEEDS WHAT TAKES IT, compiled under its own name; with branches as well,
// only a tag whose commit is on one, which a tree with no history cannot show.
func TestATagFeedsWhatTakesIt(t *testing.T) {
	tagged := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tagged, "project.yaml"), []byte(
		"name: tagged\n"+
			"environments:\n"+
			"    production:\n        tags: ['v[0-9]+\\.[0-9]+\\.[0-9]+']\n"+
			"    staging:\n        branches: [main]\n        tags: ['rc-.*']\n"), 0o644))

	for ref, fed := range map[string][]string{
		"refs/tags/v1.2.3":   {"production"},
		"refs/tags/v1.2":     nil,
		"refs/tags/rc-1":     nil,
		"refs/heads/main":    nil,
		"refs/heads/feature": nil,
	} {
		w := work()
		w.Ref = ref
		o := &out{}
		environments, err := builder(t, &checkout{dir: tagged}).Plan(t.Context(), w, o)
		require.NoError(t, err, ref)
		require.Equal(t, fed, environments, ref)
	}

	w := work()
	w.Ref = "refs/tags/v1.2.3"
	o := &out{deployed: map[string]manifests.Publication{}}
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: tagged}), w, o))
	require.Contains(t, o.String(), "v1.2.3 feeds production")
	require.Contains(t, o.deployed, "production", "a tag's deploy compiles and publishes as a branch's does")
}

func TestWhatItCannotBeBuiltWithout(t *testing.T) {
	_, err := deploy.New()
	require.ErrorIs(t, err, deploy.ErrNoCheckout)

	// A cloud with a zone gives each deployment its domain, which takes cm.
	_, err = deploy.New(deploy.WithCheckout(&checkout{}), deploy.WithCloudFqdn("acme.example"))
	require.ErrorIs(t, err, deploy.ErrNoGenerated)
	_, err = deploy.New(deploy.WithCheckout(&checkout{}))
	require.NoError(t, err, "a cloud with no zone has no domain to give")

	_, err = deploy.New(deploy.WithGenerated(nil))
	require.ErrorContains(t, err, "generated")

	_, err = deploy.New(deploy.WithSrv(nil))
	require.ErrorContains(t, err, "srv")

	_, err = deploy.New(deploy.WithCheckout(nil))
	require.ErrorContains(t, err, "checkout")
}

func TestConfigThatDoesNotCompile(t *testing.T) {
	broken := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(broken, "project.yaml"),
		[]byte("name: broken\nenvironments:\n    prod:\n        branches: [\"*\"]\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(broken, "zone"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(broken, "zone", "bad.yaml"),
		[]byte("id: 3011aa5b-db11-89f5-a04e-842c06d1683b\nnot_a_key: 1\n"), 0o644))

	err := pushed(t.Context(), builder(t, &checkout{dir: broken}), work(), &out{})
	require.ErrorContains(t, err, "not_a_key")

	// A directory with no project at all.
	err = pushed(t.Context(), builder(t, &checkout{dir: filepath.Join(t.TempDir(), "nothing")}),
		work(), &out{})
	require.Error(t, err)
}

func TestCmFailingIsNotARefusal(t *testing.T) {
	dir := fixture(t, basicFixture)

	d, err := deploy.New(
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithDomains(provenAll()),
		deploy.WithGenerated(&labels{err: errors.New("cm is down")}),
		deploy.WithCloudFqdn("acme.example"),
		deploy.WithCheckout(&checkout{dir: dir}),
	)
	require.NoError(t, err)

	var log out
	err = pushed(t.Context(), d, work(), &log)
	require.ErrorContains(t, err, "cm is down")
	require.ErrorContains(t, err, "prod's generated domain")
	require.NotErrorIs(t, err, deploy.ErrNotConfiguration)
	require.NotErrorIs(t, err, deploy.ErrBroken)
	require.Empty(t, log.deployed, "nothing is handed over without its names")
}

// misspelled hands out a label that is no DNS label, which no generated name can be
// spelled with.
type misspelled struct{}

func (misspelled) Assign(context.Context, *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error) {
	return &cmv1.GeneratedDomain{Label: "Not_A.Label"}, nil
}

func TestALabelThatIsNoDNSLabelIsRefused(t *testing.T) {
	d := builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithCloudFqdn("acme.example"), deploy.WithGenerated(misspelled{}))
	err := pushed(t.Context(), d, work(), &out{})
	require.ErrorIs(t, err, deploy.ErrBroken)
	require.ErrorContains(t, err, `"Not_A.Label"`)
}

// A RUN THAT CANNOT HAND OVER WHAT IT COMPILED FAILS, after the compile said so.
func TestARunThatCannotHandOverItsDeploymentFails(t *testing.T) {
	log := out{refuse: errors.New("the run's output is closed")}
	err := pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}), work(), &log)
	require.ErrorContains(t, err, "the run's output is closed")
	require.Contains(t, log.String(), "compiled ", "the compile ran and said so")
}

func TestACodePushIsDelegated(t *testing.T) {
	dir := fixture(t, basicFixture)
	b := &builderStub{}

	d, err := deploy.New(
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithDomains(provenAll()),
		deploy.WithGenerated(&labels{}),
		deploy.WithSrv(&srvIDs{}),
		deploy.WithCheckout(&checkout{dir: dir}),
		deploy.WithBuilder(b),
	)
	require.NoError(t, err)

	w := work()
	w.RepositoryKey, w.Configures = "github.com/acme/shop-code", false

	var log out
	require.NoError(t, pushed(t.Context(), d, w, &log))
	require.Equal(t, 1, b.calls, "the code push went to the builder")
	require.Equal(t, w.RepositoryKey, b.saw.RepositoryKey)
	require.Nil(t, b.from, "and reads what to build from what is published")
	require.Contains(t, log.String(), "delegated")
	require.Empty(t, log.deployed, "a code push compiles no deployment")

	// A CONFIGURATION PUSH COMPILES, THEN BUILDS: a bare path is in the
	// configuration repository, so the builder is handed the same push with the
	// project it just compiled, which nothing has published yet.
	b.calls = 0
	log = out{}
	require.NoError(t, pushed(t.Context(), d, work(), &log))
	require.Equal(t, 1, b.calls)
	require.Equal(t, work().RepositoryKey, b.saw.RepositoryKey)
	require.NotNil(t, b.from)
	require.Equal(t, log.compiledProject(t, "prod").ID(), b.from.ID())
	require.Equal(t, len(log.deployed["prod"].Views), b.destinations, "for the destinations it cut it for")
	require.Equal(t, 1, b.destinations)
	require.Less(t, strings.Index(log.String(), "compiled to"), strings.Index(log.String(), "delegated"), "compiled before it built")
}

func TestACodePushThatFails(t *testing.T) {
	d, err := deploy.New(
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithDomains(provenAll()),
		deploy.WithGenerated(&labels{}),
		deploy.WithSrv(&srvIDs{}),
		deploy.WithCheckout(&checkout{dir: fixture(t, basicFixture)}),
		deploy.WithBuilder(&builderStub{err: errors.New("the toolchain is not installed")}),
	)
	require.NoError(t, err)

	w := work()
	w.RepositoryKey, w.Configures = "github.com/acme/shop-code", false
	require.ErrorContains(t, pushed(t.Context(), d, w, &out{}), "the toolchain is not installed")
}

func TestWithBuilderRefusesNil(t *testing.T) {
	_, err := deploy.New(deploy.WithBuilder(nil))
	require.ErrorContains(t, err, "builder")
}

type builderStub struct {
	calls        int
	saw          builderclient.Work
	from         *specs.Project
	destinations int
	err          error
}

// Plan is the deployments a code push feeds, as the builder reads them from what the
// project publishes.
func (b *builderStub) Plan(_ context.Context, w builderclient.Work, out io.Writer) ([]string, error) {
	fmt.Fprintln(out, "planned")
	return []string{"prod"}, nil
}

func (b *builderStub) Build(_ context.Context, w builderclient.Work, out builderclient.Output) error {
	b.calls++
	b.saw = w
	if b.err != nil {
		return b.err
	}
	fmt.Fprintln(out, "delegated")
	return nil
}

func (b *builderStub) BuildFrom(ctx context.Context, w builderclient.Work, p *specs.Project, destinations int, out builderclient.Output) error {
	b.from, b.destinations = p, destinations
	return b.Build(ctx, w, out)
}

func TestAPushCompilesUnderTheProjectItsRepositoryIsLinkedTo(t *testing.T) {
	c := &checkout{dir: fixture(t, basicFixture)}

	w := work()
	w.ProjectID = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, c), w, &log))
	require.Equal(t, w.ProjectID, log.compiledProject(t, "prod").ID())
}

func TestAnUnprovenZoneIsRefusedBeforeAnythingCompiles(t *testing.T) {
	none := &domains{}
	var log out
	err := pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithDomains(none)), work(), &log)
	require.ErrorIs(t, err, deploy.ErrUnproven)
	require.ErrorContains(t, err, "example.com: no TXT record")
	require.ErrorContains(t, err, "tau domain claim example.com")
	require.Empty(t, log.deployed)

	d, err := deploy.New(
		deploy.WithRegions(schema.WithRegion("region-1")),
		deploy.WithCheckout(&checkout{dir: fixture(t, basicFixture)}),
	)
	require.NoError(t, err)
	err = pushed(t.Context(), d, work(), &out{})
	require.ErrorIs(t, err, deploy.ErrUnproven)
	require.ErrorContains(t, err, "this cloud proves no domain")

	_, err = deploy.New(deploy.WithDomains(nil))
	require.ErrorContains(t, err, "domains must not be nil")
}

func TestAProvenZonePublishes(t *testing.T) {
	proven := provenAll()
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithDomains(proven)), work(), &out{}))
	require.Equal(t, 1, proven.asked)
}

func TestWhatAPushDeploysIsCompiledPerEnvironmentItFeeds(t *testing.T) {
	projects, err := deploy.Compiled(shopID, fixture(t, basicFixture), "main")
	require.NoError(t, err)
	require.Contains(t, projects, "prod")
	require.NotNil(t, projects["prod"])

	require.Equal(t, shopID, projects["prod"].ID())

	_, err = deploy.Compiled(shopID, t.TempDir(), "main")
	require.Error(t, err)
}
