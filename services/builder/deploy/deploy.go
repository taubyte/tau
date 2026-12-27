// Package deploy is what a push to a project's configuration repository does: a
// deploy is a commit that arrived through plm's ingress, was authorized, and became
// a watched job. It compiles the job's deployment and hands it to the run, which
// publishes it once the run has succeeded.
//
// The pushed branch picks the deployments through the project's environment
// table, each one a job of its own. Each deployment is its own compile, since
// per-environment keys resolve differently. A push to a code
// repository is delegated to services/builder/artifact, and refused by name on a
// node without a builder.
package deploy

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/mapping"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/builder/artifact"
	builderclient "github.com/taubyte/tau/services/builder/client"
	cm "github.com/taubyte/tau/services/cm/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

var (
	// ErrNotConfiguration is a code push on a node with nothing to build code with,
	// refused by name rather than succeeding having done nothing.
	ErrNotConfiguration = errors.New("deploy: this repository is not the project's configuration, and this node was not given anything to build code with")

	// ErrNoDeployment is a project that declares no deployment.
	ErrNoDeployment = errors.New("deploy: no deployment is declared")

	ErrNoCheckout = errors.New("deploy: no way to read a repository")

	// ErrNoGenerated is a cloud with a zone and nothing to assign a deployment its
	// generated domain.
	ErrNoGenerated = errors.New("deploy: the cloud has a zone and nothing assigns a deployment its generated domain")

	// ErrBroken is a project the audit calls broken, or cannot cut into views here.
	ErrBroken = errors.New("deploy: broken, so nothing is published")

	// ErrUnproven is a zone the project has not proven is its own, by the TXT
	// record `tau domain claim` prints. A deploy that published it would let
	// any project answer for any domain.
	ErrUnproven = errors.New("deploy: a custom domain is not proven to be the project's")

	// ErrUncovered is a provided certificate whose upload does not cover a name the
	// deployment declares for it: it was checked against the names declared when it
	// was uploaded, and a push added more.
	ErrUncovered = errors.New("deploy: a provided certificate's upload does not cover its names")

	// ErrNotServed is a declaration this cloud would serve weaker than written:
	// an external zone, whose updater nothing calls, so its provider would never
	// be told the names the cloud serves in it; mail received by an smtp resource,
	// which postmaster does not take yet; an ssh gateway, which nothing runs; and a
	// proxy on a node with nothing to assign its SRV id.
	ErrNotServed = errors.New("deploy: this cloud cannot serve the project as declared")
)

// Domains proves a custom domain is a project's. services/cm's Domains is one.
type Domains interface {
	Prove(ctx context.Context, project, fqdn string) error
}

// Generated assigns each deployment its generated domain, whose label its
// generated names sit under. services/cm's Generated is one.
type Generated interface {
	Assign(ctx context.Context, d *cmv1.DeploymentRef) (*cmv1.GeneratedDomain, error)
}

// Srv assigns each proxy of a deployment the id its SRV records are found at.
// services/cm's Srv is one.
type Srv interface {
	Assign(ctx context.Context, r *cmv1.ResourceRef) (*cmv1.SrvName, error)
}

// Certificates reads the newest certificate cm keeps for a project's certificate,
// its chain only. services/cm's Kept is one.
type Certificates interface {
	Held(ctx context.Context, ref *cmv1.CertificateRef, provided bool) (*cmv1.Issued, error)
}

// Checkout puts one commit (never just the branch head) of a repository in a
// directory on this machine, since a build bind-mounts it.
type Checkout interface {
	// Checkout returns the directory holding the tree at `commit`, read as
	// projectID reads the repository, plus a function that releases whatever it
	// took.
	Checkout(ctx context.Context, projectID, repositoryKey, branch, commit string) (dir string, done func(), err error)
}

// Builder is what a code push becomes, and what a configuration push becomes once
// compiled (bare-path resources). An interface so this package does not import
// the container builder.
type Builder interface {
	// Plan is which environments a code push feeds.
	Plan(ctx context.Context, w builderclient.Work, out io.Writer) ([]string, error)
	// Build builds what a code push backs, in the deployment as published.
	Build(ctx context.Context, w builderclient.Work, out builderclient.Output) error
	// BuildFrom builds what p, the project a configuration push just compiled for
	// destinations destinations, backs in the pushed repository.
	BuildFrom(ctx context.Context, w builderclient.Work, p *specs.Project, destinations int, out builderclient.Output) error
}

// Deploy is a builderclient.Builder.
type Deploy struct {
	generated Generated
	srv       Srv
	checkout  Checkout

	// builder runs a push to a code repository, when this node was given one.
	builder Builder

	// regions answers where a deployment runs; see WithRegions.
	regions schema.Regions

	// cloudFqdn completes generated names; a name that cannot be completed is
	// reported rather than published half-formed.
	cloudFqdn string

	domains      Domains
	certificates Certificates
}

var _ builderclient.Executor = (*Deploy)(nil)

// New builds a deploy builder.
func New(opts ...Option) (*Deploy, error) {
	var o options
	for _, apply := range opts {
		if err := apply(&o); err != nil {
			return nil, fmt.Errorf("deploy: option: %w", err)
		}
	}

	switch {
	case o.checkout == nil:
		return nil, ErrNoCheckout
	case o.cloudFqdn != "" && o.generated == nil:
		return nil, ErrNoGenerated
	}

	regions := o.regions
	if regions == nil {
		regions = schema.WithNoRegions()
	}

	return &Deploy{
		generated: o.generated,
		srv:       o.srv,
		checkout:  o.checkout,
		builder:   o.builder,
		cloudFqdn: o.cloudFqdn,
		regions:   regions,
		domains:   o.domains,

		certificates: o.certificates,
	}, nil
}

// Plan reads which environments the push feeds: a configuration push from the
// pushed commit itself, so one that adds an environment builds it; a code push from
// what the project publishes, through the builder. A push that feeds none is planned
// as nothing to build.
func (d *Deploy) Plan(ctx context.Context, w builderclient.Work, out io.Writer) ([]string, error) {
	push, err := artifact.PushOf(w)
	if err != nil {
		return nil, err
	}

	if !w.Configures {
		if d.builder == nil {
			return nil, ErrNotConfiguration
		}
		return d.builder.Plan(ctx, w, out)
	}

	dir, done, err := d.checkout.Checkout(ctx, w.ProjectID, w.RepositoryKey, push.Branch, w.CommitSHA)
	if err != nil {
		return nil, fmt.Errorf("deploy: reading %s at %s: %w", w.RepositoryKey, short(w.CommitSHA), err)
	}
	defer done()

	declared, err := declaredIn(fsys.Dir(dir))
	if err != nil {
		return nil, err
	}
	if push, err = artifact.Landed(push, declared, dir, w.CommitSHA); err != nil {
		return nil, err
	}
	names := schema.DeploymentNames(declared, push)
	artifact.SayFed(out, push, names)
	return names, nil
}

// Run publishes what the pushed commit compiles to for the job's one environment,
// then builds what it backs. Each environment is its own job, so one that fails to
// compile does not hold back another.
func (d *Deploy) Run(ctx context.Context, w builderclient.Work, out builderclient.Output) error {
	push, err := artifact.PushOf(w)
	if err != nil {
		return err
	}

	if !w.Configures {
		// A code push is the builder's job; this is the one place that tells the two
		// apart.
		if d.builder == nil {
			return ErrNotConfiguration
		}
		return d.builder.Build(ctx, w, out)
	}

	dir, done, err := d.checkout.Checkout(ctx, w.ProjectID, w.RepositoryKey, push.Branch, w.CommitSHA)
	if err != nil {
		return fmt.Errorf("deploy: reading %s at %s: %w", w.RepositoryKey, short(w.CommitSHA), err)
	}
	defer done()

	name := w.Environment
	compiled, p, flat, err := compileFor(fsys.Dir(dir), w.ProjectID, push.Name(), name)
	if err != nil {
		return err
	}
	views, err := d.cut(flat, name, out)
	if err != nil {
		return err
	}
	say(out, "compiled %s", name)

	if external := p.ExternalZones(); len(external) > 0 {
		return fmt.Errorf("%w: zone %s is external, and this cloud calls no updater yet", ErrNotServed, external[0].Name)
	}
	for _, kind := range []string{specs.KindSmtp, specs.KindSsh} {
		if declared := p.Declared(kind); len(declared) > 0 {
			return fmt.Errorf("%w: %s %s, and nothing in this cloud serves %s yet", ErrNotServed, kind, declared[0], kind)
		}
	}
	proven := map[string]bool{}
	for _, z := range p.Zones() {
		if err := d.prove(ctx, w.ProjectID, z.Fqdn, proven); err != nil {
			return err
		}
	}
	if err := d.covered(ctx, w.ProjectID, p, out); err != nil {
		return err
	}

	// A CLOUD WITH A ZONE GIVES THE DEPLOYMENT ITS DOMAIN, kept across its deploys,
	// which its generated names sit under.
	place := specs.Place{Cloud: d.cloudFqdn}
	if d.cloudFqdn != "" {
		domain, err := d.generated.Assign(ctx, &cmv1.DeploymentRef{Project: w.ProjectID, Environment: name})
		if err != nil {
			return fmt.Errorf("deploy: %s's generated domain: %w", name, err)
		}
		place.Deployment = domain.GetLabel()
	}
	regions := []string{""}
	if len(views) > 0 {
		regions = regions[:0]
		for _, v := range views {
			regions = append(regions, v.Destination)
		}
	}
	for _, region := range regions {
		at := place
		at.Region = region
		if d.cloudFqdn != "" && at.Name("label") == "" {
			return fmt.Errorf("%w: %s: a generated name is spelled with the deployment's label %q and region %q, and one of them is not a DNS label", ErrBroken, name, place.Deployment, region)
		}
	}
	// EACH PROXY IS GIVEN ITS SRV ID before anything is published, so a node serving
	// it finds the id its port is answered at.
	proxies := p.IDs(specs.KindProxy)
	if len(proxies) > 0 && d.srv == nil {
		return fmt.Errorf("%w: proxy %s, and nothing here assigns its SRV id", ErrNotServed, p.Declared(specs.KindProxy)[0])
	}
	srvs := make([]*cmv1.SrvName, 0, len(proxies))
	for _, id := range proxies {
		srv, err := d.srv.Assign(ctx, &cmv1.ResourceRef{Deployment: &cmv1.DeploymentRef{Project: w.ProjectID, Environment: name}, Resource: id})
		if err != nil {
			return fmt.Errorf("deploy: %s's SRV id for proxy %s: %w", name, id, err)
		}
		srvs = append(srvs, srv)
	}

	hosts, incomplete := hostsOf(p, place, views)
	if err := out.Deploy(manifests.Publication{Compiled: compiled, Hosts: hosts, Views: views}); err != nil {
		return err
	}
	say(out, "%s compiled to %s, which is published once this run succeeds", name, manifests.IDOf(compiled))
	for _, host := range hosts {
		say(out, "    %s", host)
	}
	for _, host := range incomplete {
		say(out, "    %s.<deployment>.<cloud fqdn> — not published; this cloud was not told its own zone", host)
	}
	for i, id := range proxies {
		_, scope, proxy, _ := p.Locate(id)
		say(out, "    SRV %s — proxy %s", cmp.Or(srvs[i].GetFqdn(), srvs[i].GetId()), specs.PathOf(scope, proxy))
	}

	// A BARE PATH IS IN THIS REPOSITORY, so what it backs is built from this
	// commit, from the project it just compiled.
	if d.builder != nil {
		return d.builder.BuildFrom(ctx, w, p, len(views), out)
	}
	return nil
}

// covered refuses a deployment declaring a name its provided certificate's upload
// does not cover, before anything publishes. One with nothing uploaded yet is
// deployed, its names failing their handshakes until one is.
func (d *Deploy) covered(ctx context.Context, projectID string, p *specs.Project, out builderclient.Output) error {
	for _, id := range p.IDs(specs.KindCertificate) {
		declared, err := cm.DeclaredOf(projectID, p, id)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBroken, err)
		}
		if !declared.Provided {
			continue
		}
		_, scope, name, _ := p.Locate(id)
		path := specs.PathOf(scope, name)
		if d.certificates == nil {
			return fmt.Errorf("%w: certificate %s is provided, and nothing here reads what cm holds", ErrNotServed, path)
		}
		held, err := d.certificates.Held(ctx, declared.Ref(), true)
		switch {
		case errors.Is(err, cm.ErrNotKept):
			say(out, "certificate %s is provided, and nothing is uploaded for it yet: its names fail their handshakes until `tau certificate upload` sends one", path)
			continue
		case err != nil:
			return fmt.Errorf("deploy: certificate %s: %w", path, err)
		}
		block, _ := pem.Decode(held.GetChain())
		if block == nil {
			return fmt.Errorf("deploy: certificate %s: cm holds no chain for it", path)
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return fmt.Errorf("deploy: certificate %s: %w", path, err)
		}
		if missing := cm.Uncovered(leaf, declared.Bare()); len(missing) > 0 {
			return fmt.Errorf("%w: certificate %s's upload does not cover %s: upload one that does with `tau certificate upload`, then push again", ErrUncovered, path, strings.Join(missing, ", "))
		}
	}
	return nil
}

// prove refuses a zone that is not the project's, before anything publishes.
// The cloud's generated names are its own and are never asked about.
func (d *Deploy) prove(ctx context.Context, projectID, fqdn string, proven map[string]bool) error {
	fqdn = strings.ToLower(strings.TrimSuffix(fqdn, "."))
	if proven[fqdn] {
		return nil
	}
	if d.domains == nil {
		return fmt.Errorf("%w: %s: this cloud proves no domain", ErrUnproven, fqdn)
	}
	if err := d.domains.Prove(ctx, projectID, fqdn); err != nil {
		return fmt.Errorf("%w: %s: %w — run `tau domain claim %s` and set the TXT record it prints", ErrUnproven, fqdn, err, fqdn)
	}
	proven[fqdn] = true
	return nil
}

// Compiled is what a push of the tree at dir to branch deploys for project: the
// project each environment it feeds compiles to, compiled as a deploy compiles it.
func Compiled(project, dir, branch string) (map[string]*specs.Project, error) {
	tree := fsys.Dir(dir)
	declared, err := declaredIn(tree)
	if err != nil {
		return nil, err
	}
	names := schema.DeploymentNames(declared, schema.Push{Branch: branch})
	out := make(map[string]*specs.Project, len(names))
	for _, name := range names {
		_, p, _, err := compileFor(tree, project, branch, name)
		if err != nil {
			return nil, err
		}
		out[name] = p
	}
	return out, nil
}

// declaredIn is the environment table of the configuration tree, which declares one.
func declaredIn(tree fsys.FS) ([]schema.Environment, error) {
	declared, err := schema.EnvironmentsOf(tree, "/")
	if err != nil {
		return nil, fmt.Errorf("deploy: reading the environment table: %w", err)
	}
	if len(declared) == 0 {
		return nil, fmt.Errorf("%w: the project declares no environments", ErrNoDeployment)
	}
	return declared, nil
}

// compileFor compiles a config tree for one deployment of project, with the
// declared environment set so other environments' suffixed keys are not typos. The
// bytes are the compiled object's message, which pkg/specs reads.
func compileFor(tree fsys.FS, project, branch, environment string) ([]byte, *specs.Project, map[string]any, error) {
	declared, err := schema.EnvironmentsOf(tree, "/")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: reading the environment table: %w", err)
	}

	options := []schema.Option{
		schema.WithVirtual(tree, "/"),
		schema.WithProject(project),
		schema.WithEnvironments(schema.EnvironmentNames(declared)...),
		schema.WithBranch(branch),
		schema.WithEnvironment(environment),
	}

	c, err := schema.New(options...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: reading the configuration: %w", err)
	}

	obj, _, err := c.Compile(context.Background())
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: compiling %s: %w", environment, err)
	}

	msg, err := specs.Map(obj)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: %w", err)
	}
	// Read back, which checks it, before anything is encoded to publish.
	p, err := specs.Of(msg)
	if errors.Is(err, specs.ErrIncoherent) {
		return nil, nil, nil, fmt.Errorf("%w: %s: %w", ErrBroken, environment, err)
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: reading back what was compiled: %w", err)
	}
	compiled, err := specs.Encode(msg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("deploy: %w", err)
	}
	return compiled, p, obj.Flat(), nil
}

// cut asks this cloud's Regions where a deployment runs and cuts it into one view
// per served region. What cannot be cut is refused before anything publishes;
// everything short of that goes to the build log.
func (d *Deploy) cut(flat map[string]any, environment string, out builderclient.Output) ([]manifests.View, error) {
	views, findings, err := schema.Views(flat, schema.WithRegions(d.regions), schema.AuditIn(environment))
	var refused []string
	for _, f := range findings {
		if f.Severity == schema.Broken {
			refused = append(refused, f.String())
			continue
		}
		say(out, "%s: %s", environment, f)
	}
	if len(refused) > 0 || err != nil {
		if len(refused) == 0 {
			refused = append(refused, err.Error())
		}
		return nil, fmt.Errorf("%w: %s: %s", ErrBroken, environment, strings.Join(refused, "; "))
	}

	regions := make([]string, 0, len(views))
	for region := range views {
		regions = append(regions, region)
	}
	sort.Strings(regions)
	cut := make([]manifests.View, 0, len(regions))
	for _, region := range regions {
		v := views[region]
		msg, err := specs.MapSource(mapping.Plain(v.Object))
		if err != nil {
			return nil, fmt.Errorf("deploy: the %s view: %w", region, err)
		}
		if err := specs.Checked(msg); err != nil {
			return nil, fmt.Errorf("%w: %s: the %s view: %w", ErrBroken, environment, region, err)
		}
		b, err := specs.Encode(msg)
		if err != nil {
			return nil, fmt.Errorf("deploy: %w", err)
		}
		cut = append(cut, manifests.View{Destination: region, Compiled: b})
		if v.Empty() {
			say(out, "%s in %s: nothing placed", environment, region)
		} else {
			say(out, "%s in %s: %d resources", environment, region, len(v.Roles))
		}
	}
	return cut, nil
}

// hostsOf gives each view the names its destination answers on, and is every name
// the deployment answers on and the generated labels that could not be completed.
// A generated name is one per destination, under its region, or one in place for
// a publication with no views. A zone's apex is
// included: it is how a DNS query finds the project's records.
func hostsOf(p *specs.Project, place specs.Place, views []manifests.View) (hosts, incomplete []string) {
	var named []string
	for _, h := range p.Hosts() {
		if !h.Generated {
			named = append(named, h.Fqdn)
		}
	}
	// Never generated: a zone is the author's, delegated here.
	for _, z := range p.Zones() {
		named = append(named, z.Fqdn)
	}

	in := func(at specs.Place) []string {
		own := append([]string(nil), named...)
		for _, h := range p.Hosts() {
			if !h.Generated {
				continue
			}
			if fqdn := h.In(at); fqdn != "" {
				own = append(own, fqdn)
			} else {
				incomplete = append(incomplete, h.Fqdn)
			}
		}
		return canonical(own)
	}
	if len(views) == 0 {
		hosts = in(place)
	}
	for i := range views {
		at := place
		at.Region = views[i].Destination
		views[i].Hosts = in(at)
		hosts = append(hosts, views[i].Hosts...)
	}
	slices.Sort(incomplete)
	return canonical(hosts), slices.Compact(incomplete)
}

// canonical is names as manifests keeps them: canonical, sorted, without repeats.
func canonical(names []string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n = manifests.CanonicalHost(n); n != "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// say writes one line of the build log. A write that fails is not a build that
// failed: the log is somebody watching, and the deploy is the point.
func say(out io.Writer, format string, args ...any) {
	fmt.Fprintf(out, format+"\n", args...)
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}
