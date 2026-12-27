package artifact_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/vault"
	"github.com/taubyte/tau/services/builder/artifact"
	builderclient "github.com/taubyte/tau/services/builder/client"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/manifests/manifeststest"
	registry "github.com/taubyte/tau/services/registry/client"
)

const (
	basicFixture = "../../../pkg/tcc/taubyte/v2/fixtures/basic"
	envsFixture  = "../../../pkg/tcc/taubyte/v2/fixtures/environments"

	mainRepo   = "github.com/acme/shop-config"
	paylibRepo = "github.com/acme/paylib"
	projectID  = "shop"
)

type projects struct {
	main string
	err  error
}

func (p projects) MainRepository(context.Context, string) (string, error) { return p.main, p.err }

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

// engine records what it was asked to plm and answers with the spec's own
// shape, so a test can see exactly what reached it.
type engine struct {
	mu    sync.Mutex
	specs []artifact.Spec
	err   error
}

func (e *engine) Make(_ context.Context, spec artifact.Spec, log io.Writer) (io.ReadCloser, error) {
	e.mu.Lock()
	e.specs = append(e.specs, spec)
	e.mu.Unlock()

	if e.err != nil {
		return nil, e.err
	}
	fmt.Fprintf(log, "ran %s in %s\n", imageOf(spec), spec.Dir)
	return io.NopCloser(strings.NewReader("built " + spec.Output)), nil
}

// imageOf is the toolchain of a recipe's first step, which is how these tests tell
// one recipe from another.
func imageOf(spec artifact.Spec) string {
	if len(spec.Steps) == 0 {
		return ""
	}
	return spec.Steps[0].Image
}

func (e *engine) seen() []artifact.Spec {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]artifact.Spec(nil), e.specs...)
}

// out is a builderclient.Output that keeps what it was handed.
type out struct {
	mu     sync.Mutex
	log    bytes.Buffer
	assets map[string]string
	trees  map[string]string
	err    error
	// environment is the one the job being run builds, as the builder's output knows.
	environment string
	// limits is what each asset was handed over held to, in order.
	limits []registry.Limits
}

func newOut() *out { return &out{assets: map[string]string{}, trees: map[string]string{}} }

func (o *out) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.log.Write(p)
}

func (o *out) Asset(_ context.Context, resourceID string, limits registry.Limits, content io.Reader) error {
	if o.err != nil {
		return o.err
	}
	body, err := io.ReadAll(content)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.limits = append(o.limits, limits)
	// The same shape a builder composes, so what these tests read back is
	// what a real record holds.
	o.assets[o.environment+"/"+resourceID] = string(body)
	return nil
}

func (o *out) Tree(_ context.Context, resourceID string, limits registry.Limits, archive io.Reader) error {
	body, err := io.ReadAll(archive)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.limits = append(o.limits, limits)
	o.trees[o.environment+"/"+resourceID] = string(body)
	return nil
}

// Deploy is refused: a build hands over artifacts, never a deployment.
func (o *out) Deploy(manifests.Publication) error {
	return errors.New("a build compiles no deployment")
}

func (o *out) Critical(ctx context.Context, _ string, step func(context.Context) error) error {
	return step(ctx)
}

func (o *out) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.log.String()
}

func (o *out) stored() map[string]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	copied := map[string]string{}
	for k, v := range o.assets {
		copied[k] = v
	}
	return copied
}

// Its own fixture: the shared ones carry a dockerfile plm and a sourceless
// package, tested separately below.
const everyBranch = "environments:\n    prod:\n        branches: [\"*\"]\n"

func projectConfig(t *testing.T, environments string, resources map[string]string) string {
	t.Helper()

	dir := t.TempDir()
	body := "name: shop\n" + environments
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project.yaml"), []byte(body), 0o644))

	for path, content := range resources {
		full := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	return dir
}

// steps is a package's build of one step.
func steps(image string, commands ...string) string {
	out := "build:\n    steps:\n        - name: build\n          image: " + image + "\n          commands:\n"
	for _, c := range commands {
		out += "              - " + c + "\n"
	}
	return out
}

// oneEnvironment is a project with a package in its own repository and one in the
// project's.
func oneEnvironment(t *testing.T) string {
	t.Helper()
	return projectConfig(t, everyBranch, map[string]string{
		"function/reserve.yaml": "id: 8c90b87c-bf37-86b5-b34d-1e86b1eeea2b\npackage: reserve-code\n" +
			"execution:\n    call: reserve\n    timeout: 15s\n    memory: 32MB\n",
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
			"source: services/reserve\noutput: target/release/reserve.wasm\n" +
			steps("rust:1.83", "cargo fetch --locked", "cargo build --release"),
		"package/paylib.yaml": "id: e4d2bec8-5f61-814e-bc3c-f51ca5e1ad49\nwasm: {}\n" +
			"source:\n    git: https://github.com/acme/paylib\n    branch: main\noutput: paylib.wasm\n" +
			steps("taubyte/go-wasi:v2", ".taubyte/build.sh"),
	})
}

// perEnvironment is one package whose build differs by deployment: in a value its
// recipe reads, and in where the artifact lands.
func perEnvironment(t *testing.T) string {
	t.Helper()
	return projectConfig(t,
		"environments:\n"+
			"    production:\n        branches: [main]\n"+
			"        shadows:\n            ab:\n                branches: [main]\n"+
			"    preview:\n        branches: [\"*\"]\n"+
			"    staging:\n        branches: [\"release/*\"]\n",
		map[string]string{
			"function/reserve.yaml": "id: 8c90b87c-bf37-86b5-b34d-1e86b1eeea2b\npackage: reserve-code\n" +
				"execution:\n    call: reserve\n    timeout: 15s\n    memory: 32MB\n",
			"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
				"source: services/reserve\n" +
				"output: target/release/reserve.wasm\noutput_preview: target/debug/reserve.wasm\n" +
				"variables:\n    PROFILE:\n        value: release\n        value_preview: dev\n" +
				steps("rust:1.83", "cargo build --profile $PROFILE"),
		})
}

// deployed compiles a configuration for each environment and publishes it,
// which is exactly what a configuration repository's deploy leaves behind.
func deployed(t *testing.T, dir string, environments ...string) manifests.Table {
	t.Helper()

	r := manifeststest.Memory(t)
	if len(environments) == 0 {
		environments = []string{"prod"}
	}
	for _, environment := range environments {
		_, err := r.Publish(t.Context(), manifests.Publication{
			Project: projectID, Environment: environment, Revision: 1, Compiled: compiledFor(t, dir, environment),
		})
		require.NoError(t, err)
	}
	return r
}

// compiledFor is the configuration at dir compiled for one environment, as a deploy
// compiles it.
func compiledFor(t *testing.T, dir, environment string) []byte {
	t.Helper()
	declared, err := schema.EnvironmentsOf(fsys.Dir(dir), "/")
	require.NoError(t, err)

	c, err := schema.New(
		schema.WithLocal(dir),
		schema.WithBranch("main"),
		schema.WithProject(projectID),
		schema.WithEnvironments(schema.EnvironmentNames(declared)...),
		schema.WithEnvironment(environment),
	)
	require.NoError(t, err)

	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)

	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	compiled, err := specs.Encode(mapped)
	require.NoError(t, err)
	return compiled
}

// planned is a push as build runs it: the plan, then one job per environment
// it names, each told its own.
func planned(ctx context.Context, b *artifact.Builder, w builderclient.Work, o *out) error {
	environments, err := b.Plan(ctx, w, o)
	if err != nil {
		return err
	}
	for _, environment := range environments {
		o.mu.Lock()
		o.environment = environment
		o.mu.Unlock()
		w.Environment = environment
		if err := b.Build(ctx, w, o); err != nil {
			return err
		}
	}
	return nil
}

func work(repository string) builderclient.Work {
	return builderclient.Work{
		JobID:         "job",
		RepositoryKey: repository,
		Ref:           "refs/heads/main",
		CommitSHA:     "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c",
		ProjectID:     projectID,
		Attempt:       1,
	}
}

func builder(t *testing.T, r artifact.Manifests, c *checkout, e *engine, main string, opts ...artifact.Option) *artifact.Builder {
	t.Helper()
	b, err := artifact.New(append([]artifact.Option{
		artifact.WithManifests(r),
		artifact.WithProjects(projects{main: main}),
		artifact.WithCheckout(c),
		artifact.WithEngine(e),
	}, opts...)...)
	require.NoError(t, err)
	return b
}

func source(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "services", "reserve"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "apps", "shop"), 0o755))
	return dir
}

func TestAPushBuildsWhatTheConfigurationSaysItMakes(t *testing.T) {
	e := &engine{}
	c := &checkout{dir: source(t)}
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), c, e, mainRepo), work(mainRepo), o))

	// Every resource whose source is a bare path in the project's own code
	// repository, and nothing else.
	specs := e.seen()
	require.NotEmpty(t, specs)

	images := map[string]bool{}
	for _, spec := range specs {
		images[imageOf(spec)] = true
	}
	require.True(t, images["rust:1.83"], "package/reserve-code")
	require.False(t, images["taubyte/go-wasi:v2"], "package/paylib is in ITS OWN repository")

	// Each artifact is filed under its deployment and its resource id.
	stored := o.stored()
	require.NotEmpty(t, stored)
	for key := range stored {
		require.True(t, strings.HasPrefix(key, "prod/"), key)
	}

	require.True(t, c.released, "the checkout is released whatever happened")
}

// A CONFIGURATION PUSH BUILDS FROM WHAT IT COMPILED, which plm has not published
// yet: nothing is read from manifests.
func TestAConfigurationPushBuildsFromWhatItCompiled(t *testing.T) {
	e := &engine{}
	o := newOut()
	o.environment = "prod"
	b := builder(t, unreachable{}, &checkout{dir: source(t)}, e, mainRepo)

	p, err := specs.Load(compiledFor(t, oneEnvironment(t), "prod"))
	require.NoError(t, err)
	w := work(mainRepo)
	w.Environment = "prod"
	require.NoError(t, b.BuildFrom(t.Context(), w, p, 1, o))

	images := map[string]bool{}
	for _, spec := range e.seen() {
		images[imageOf(spec)] = true
	}
	require.True(t, images["rust:1.83"], "package/reserve-code")
	require.NotEmpty(t, o.stored())

	w.Ref = "refs/pull/1/head"
	require.ErrorIs(t, b.BuildFrom(t.Context(), w, p, 1, newOut()), artifact.ErrNotARef)
	require.ErrorIs(t, b.Build(t.Context(), w, newOut()), artifact.ErrNotARef)
}

// WHAT IS BUILT IS HELD TO THE LIMITS ITS REVISION DECLARES for the environment, in
// the destinations it runs in: a configuration push's, the project it compiled for the
// destinations it cut, and a code push's, the revision published, none for one read
// whole. A revision declaring none holds it to none.
func TestWhatIsBuiltIsHeldToTheLimitsItsRevisionDeclares(t *testing.T) {
	dir := oneEnvironment(t)
	project, err := os.ReadFile(filepath.Join(dir, "project.yaml"))
	require.NoError(t, err)
	declaring := string(project) + "artifacts:\n    versions: 10\n    versions_prod: 3\n    size_prod: 1MiB\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project.yaml"), []byte(declaring), 0o644))
	versions, size := int64(3), int64(1<<20)
	compiled := compiledFor(t, dir, "prod")
	w := work(mainRepo)
	w.Environment = "prod"
	held := func(o *out, want registry.Limits) {
		t.Helper()
		require.NotEmpty(t, o.limits)
		for _, l := range o.limits {
			require.Equal(t, want, l)
		}
	}

	p, err := specs.Load(compiled)
	require.NoError(t, err)
	o := newOut()
	require.NoError(t, builder(t, unreachable{}, &checkout{dir: source(t)}, &engine{}, mainRepo).BuildFrom(t.Context(), w, p, 2, o))
	held(o, registry.Limits{Versions: &versions, Size: &size, Destinations: 2})

	r := manifeststest.Memory(t)
	_, err = r.Publish(t.Context(), manifests.Publication{Project: projectID, Environment: "prod", Revision: 1, Compiled: compiled,
		Views: []manifests.View{{Destination: "region-1", Compiled: []byte("region-1's view")}, {Destination: "region-2", Compiled: []byte("region-2's view")}}})
	require.NoError(t, err)
	o = newOut()
	require.NoError(t, builder(t, r, &checkout{dir: source(t)}, &engine{}, mainRepo).Build(t.Context(), w, o))
	held(o, registry.Limits{Versions: &versions, Size: &size, Destinations: 2})

	o = newOut()
	require.NoError(t, builder(t, deployed(t, dir), &checkout{dir: source(t)}, &engine{}, mainRepo).Build(t.Context(), w, o))
	held(o, registry.Limits{Versions: &versions, Size: &size})

	o = newOut()
	require.NoError(t, builder(t, deployed(t, oneEnvironment(t)), &checkout{dir: source(t)}, &engine{}, mainRepo).Build(t.Context(), w, o))
	held(o, registry.Limits{})
}

func TestTheBuildIsToldWhatThePackageIs(t *testing.T) {
	dir := projectConfig(t, everyBranch, map[string]string{
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
			"source: services/reserve\noutput: target/release/reserve.wasm\n" +
			steps("rust:1.83", "cargo build --release"),
		"package/answer-code.yaml": "id: d95354ec-3365-82b2-b6be-393cecd9c89b\n" +
			"source: services/answer\noutput: dist\nwarp:\n    language: javascript\n    entry: worker.js\n" +
			steps("node:22", "npx esbuild src/index.js --bundle --format=esm --outfile=dist/worker.js"),
	})
	e := &engine{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, dir), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), newOut()))

	types := map[string]string{}
	for _, spec := range e.seen() {
		types[spec.Output] = strings.Join([]string{spec.Type, spec.Language, spec.Entry}, " ")
	}
	require.Equal(t, map[string]string{
		"target/release/reserve.wasm": "wasm  ",
		"dist":                        "warp javascript worker.js",
	}, types)
}

// One package, a step per toolchain, in order over one checkout.
func TestEachStepNamesItsOwnToolchain(t *testing.T) {
	dir := projectConfig(t, everyBranch, map[string]string{
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
			"source: services/reserve\noutput: out.wasm\n" +
			"build:\n    steps:\n" +
			"        - name: generate\n          image: bufbuild/buf:1.47\n          commands: [buf generate]\n" +
			"        - name: compile\n          image: tinygo/tinygo:0.34\n          commands: [tinygo build -o out.wasm]\n",
	})
	e := &engine{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, dir), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), newOut()))

	seen := e.seen()
	require.Len(t, seen, 1, "one package is one build")
	require.Equal(t, []artifact.Step{
		{Name: "generate", Image: "bufbuild/buf:1.47", Commands: []string{"buf generate"}},
		{Name: "compile", Image: "tinygo/tinygo:0.34", Commands: []string{"tinygo build -o out.wasm"}},
	}, seen[0].Steps)
}

func TestAPackageWithItsOwnRepository(t *testing.T) {
	e := &engine{}
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), &checkout{dir: source(t)}, e, mainRepo), work(paylibRepo), o))

	specs := e.seen()
	require.Len(t, specs, 1)
	require.Equal(t, "taubyte/go-wasi:v2", imageOf(specs[0]))
	// A script is a step like any other: the author names it.
	require.Equal(t, []string{".taubyte/build.sh"}, specs[0].Steps[0].Commands)
	require.Equal(t, "paylib.wasm", specs[0].Output)
}

func TestTheBuildCommandsAreTheAuthors(t *testing.T) {
	e := &engine{}
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), o))

	for _, spec := range e.seen() {
		switch imageOf(spec) {
		case "rust:1.83":
			require.Equal(t, []string{"cargo fetch --locked", "cargo build --release"}, spec.Steps[0].Commands)
			require.Equal(t, "target/release/reserve.wasm", spec.Output)
			require.Equal(t, filepath.Join("services", "reserve"), spec.Path, "the commands run in the package's own directory")
			require.DirExists(t, filepath.Join(spec.Dir, "services"), "of a checkout mounted whole, so a sibling it depends on is there")
		}
	}
}

func TestOnePackageBuildsOncePerDeployment(t *testing.T) {
	e := &engine{}
	o := newOut()

	r := deployed(t, perEnvironment(t), "production", "preview", "staging", "ab")
	require.NoError(t, planned(t.Context(), builder(t, r, &checkout{dir: t.TempDir()}, e, mainRepo), work(mainRepo), o))

	// main feeds production, its shadow, and preview — but not staging.
	stored := o.stored()
	require.Contains(t, keysOf(stored), "production")
	require.Contains(t, keysOf(stored), "preview")
	require.Contains(t, keysOf(stored), "ab")
	require.NotContains(t, keysOf(stored), "staging")

	// AND WHAT THE RECIPE READS DIFFERS, which is the whole reason they are separate.
	profiles := map[string]string{}
	for _, spec := range e.seen() {
		profiles[spec.Variables["PROFILE"]] = spec.Output
	}
	require.Equal(t, "target/release/reserve.wasm", profiles["release"], "production's")
	require.Equal(t, "target/debug/reserve.wasm", profiles["dev"], "preview's")
}

func keysOf(m map[string]string) []string {
	seen := map[string]bool{}
	var out []string
	for key := range m {
		env := strings.SplitN(key, "/", 2)[0]
		if !seen[env] {
			seen[env] = true
			out = append(out, env)
		}
	}
	return out
}

func TestAProjectThatWasNeverDeployed(t *testing.T) {
	err := planned(t.Context(), builder(t, manifeststest.Memory(t), &checkout{dir: t.TempDir()}, &engine{}, mainRepo), work(mainRepo), newOut())
	require.ErrorIs(t, err, artifact.ErrNeverDeployed)
}

func TestAPushThatTouchesNothing(t *testing.T) {
	e := &engine{}
	c := &checkout{dir: t.TempDir()}
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), c, e, mainRepo), work("github.com/acme/somebody-elses"), o))

	require.Empty(t, e.seen(), "nothing was built")
	require.Empty(t, o.stored())
	require.Contains(t, o.text(), "nothing in")
	require.False(t, c.released, "and nothing was cloned to find that out")
}

func TestWhatItRefuses(t *testing.T) {
	r := deployed(t, oneEnvironment(t))

	// A ref that is neither a branch nor a tag feeds nothing a table can name.
	w := work(mainRepo)
	w.Ref = "refs/pull/1/head"
	err := planned(t.Context(), builder(t, r, &checkout{dir: t.TempDir()}, &engine{}, mainRepo), w, newOut())
	require.ErrorIs(t, err, artifact.ErrNotARef)

	// A checkout that could not read the repository names the commit, so a
	// rewritten branch is diagnosable.
	err = planned(t.Context(), builder(t, r, &checkout{err: errors.New("no such ref")}, &engine{}, mainRepo), work(mainRepo), newOut())
	require.ErrorContains(t, err, "no such ref")
	require.ErrorContains(t, err, "0f1e2d3c")

	// An engine that could not run says which resource.
	err = planned(t.Context(), builder(t, r, &checkout{dir: source(t)}, &engine{err: errors.New("the daemon is down")}, mainRepo), work(mainRepo), newOut())
	require.ErrorContains(t, err, "the daemon is down")

	// A store that could not keep what was built fails the job: an artifact
	// nobody kept is a build that reported success and produced nothing.
	broken := newOut()
	broken.err = errors.New("no space left")
	err = planned(t.Context(), builder(t, r, &checkout{dir: source(t)}, &engine{}, mainRepo), work(mainRepo), broken)
	require.ErrorContains(t, err, "no space left")
}

func TestNoMainRepositoryKnown(t *testing.T) {
	e := &engine{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), &checkout{dir: t.TempDir()}, e, ""), work(mainRepo), newOut()))
	require.Empty(t, e.seen())
}

func TestWhatItCannotBeBuiltWithout(t *testing.T) {
	_, err := artifact.New()
	require.ErrorIs(t, err, artifact.ErrNoManifests)

	r := deployed(t, oneEnvironment(t))
	_, err = artifact.New(artifact.WithManifests(r))
	require.ErrorIs(t, err, artifact.ErrNoProjects)

	_, err = artifact.New(artifact.WithManifests(r), artifact.WithProjects(projects{}))
	require.ErrorIs(t, err, artifact.ErrNoCheckout)

	_, err = artifact.New(artifact.WithManifests(r), artifact.WithProjects(projects{}),
		artifact.WithCheckout(&checkout{}))
	require.ErrorIs(t, err, artifact.ErrNoEngine)

	for _, option := range []artifact.Option{
		artifact.WithManifests(nil), artifact.WithProjects(nil),
		artifact.WithCheckout(nil), artifact.WithEngine(nil),
	} {
		_, err := artifact.New(option)
		require.Error(t, err)
	}
}

// A DOCKERFILE IS BUILT INTO AN IMAGE, with the package's variables as its arguments,
// and the image is handed over as a tree, while a step's product is handed over as
// its bytes.
func TestADockerfileBuildIsHandedOverAsAnImage(t *testing.T) {
	e := &engine{}
	config := projectConfig(t, everyBranch, map[string]string{
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
			"source: services/reserve\noutput: out.wasm\n" + steps("rust:1.83", "cargo build"),
		"package/worker-pool-code.yaml": "id: d9a3beab-acba-814a-86b2-c2d0d4b6c355\noci: {}\n" +
			"source: services/pool\nbuild:\n    dockerfile:\n        path: build/Dockerfile\n        target: runtime\n" +
			"variables:\n    GREETING:\n        value: hello\n",
	})
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, config), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), o))

	var image artifact.Spec
	for _, spec := range e.seen() {
		if spec.Dockerfile != "" {
			image = spec
		}
	}
	require.Equal(t, "services/pool", image.Path)
	require.Equal(t, "build/Dockerfile", image.Dockerfile, "relative to the source, its context")
	require.Equal(t, "runtime", image.Target)
	require.Equal(t, map[string]string{"GREETING": "hello"}, image.Variables)
	require.Empty(t, image.Steps)
	require.Equal(t, map[string]string{"prod/d9a3beab-acba-814a-86b2-c2d0d4b6c355": "built "}, o.trees)
	require.Equal(t, map[string]string{"prod/9e8d979a-aea2-8466-a7fb-4f98ebd0071b": "built out.wasm"}, o.assets)
	require.Len(t, o.limits, 2)
	require.Equal(t, o.limits[0], o.limits[1], "an image is held to the limits a step's product is")
}

// WHAT AN IMAGE BUILD CANNOT DO IS REFUSED BY NAME: an image built by steps, a
// Dockerfile's RUN reading a secret, a Dockerfile outside the source.
func TestAnImageBuildRefusesWhatItCannotDo(t *testing.T) {
	image := func(build specs.PackageBuild) artifact.Item {
		return artifact.Item{Name: "pool", Path: "services/pool", Package: specs.Package{Type: specs.PackageTypeOci, Build: build}}
	}
	dockerfile := specs.PackageBuild{Kind: specs.PackageBuildKindDockerfile, DockerfilePath: "Dockerfile"}

	spec, err := artifact.Recipe(image(dockerfile), "/checkout")
	require.NoError(t, err)
	require.Equal(t, artifact.Spec{Dir: "/checkout", Path: "services/pool", Type: specs.PackageTypeOci, Dockerfile: "Dockerfile"}, spec)

	_, err = artifact.Recipe(image(specs.PackageBuild{Kind: specs.PackageBuildKindSteps, Steps: []specs.PackageBuildStepsEntry{{Name: "b", Image: "go:1.23"}}}), "/checkout")
	require.ErrorIs(t, err, artifact.ErrNotBuiltHere)
	require.ErrorContains(t, err, "package/pool is an image built by steps, and an image is built from a Dockerfile")

	granted := image(dockerfile)
	granted.Secrets = map[string]string{"stripe": stripeID}
	_, err = artifact.Recipe(granted, "/checkout")
	require.ErrorIs(t, err, artifact.ErrNotBuiltHere)
	require.ErrorContains(t, err, "package/pool is built from a Dockerfile and granted secrets, which its RUN cannot read")

	for _, path := range []string{"../Dockerfile", ".", ""} {
		_, err = artifact.Recipe(image(specs.PackageBuild{Kind: specs.PackageBuildKindDockerfile, DockerfilePath: path}), "/checkout")
		require.ErrorContains(t, err, "which is not a file in its source", path)
	}
}

func TestAPackageWithNoSourceIsNotBuilt(t *testing.T) {
	e := &engine{}

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, envsFixture, "production"), &checkout{dir: t.TempDir()}, e, mainRepo), work(mainRepo), newOut()))
	require.Empty(t, e.seen())
}

func TestAPathThatClimbsOutIsRefusedAtCompileTime(t *testing.T) {
	escaping := projectConfig(t, everyBranch, map[string]string{
		"package/escape-code.yaml": "id: 66bb8f83-5fe1-8141-a29d-eaccab18ae0b\nwasm: {}\n" +
			"source: ../../../../etc\noutput: out\n" + steps("rust:1.83", "cat shadow"),
	})

	c, err := schema.New(schema.WithLocal(escaping), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)

	_, _, err = c.Compile(t.Context())
	require.ErrorContains(t, err, "climbs out of the repository")
}

func TestWhenItCannotAskAuth(t *testing.T) {
	b, err := artifact.New(
		artifact.WithManifests(deployed(t, oneEnvironment(t))),
		artifact.WithProjects(projects{err: errors.New("auth is down")}),
		artifact.WithCheckout(&checkout{dir: t.TempDir()}),
		artifact.WithEngine(&engine{}),
	)
	require.NoError(t, err)

	require.ErrorContains(t, b.Build(t.Context(), work(mainRepo), newOut()), "auth is down")
}

func TestWhenItCannotReadTheRegister(t *testing.T) {
	b, err := artifact.New(
		artifact.WithManifests(unreachable{}),
		artifact.WithProjects(projects{main: mainRepo}),
		artifact.WithCheckout(&checkout{dir: t.TempDir()}),
		artifact.WithEngine(&engine{}),
	)
	require.NoError(t, err)

	err = b.Build(t.Context(), work(mainRepo), newOut())
	require.ErrorContains(t, err, "manifests is unreachable")
	require.NotErrorIs(t, err, artifact.ErrNeverDeployed,
		"manifests that cannot be read is not a project that was never deployed")
}

type unreachable struct{}

func (unreachable) Environments(context.Context, string) ([]string, error) {
	return nil, errors.New("manifests is unreachable")
}
func (unreachable) Manifest(context.Context, string, string) (manifests.Manifest, manifests.ObjectID, error) {
	return manifests.Manifest{}, "", errors.New("manifests is unreachable")
}
func (unreachable) Object(context.Context, manifests.ObjectID) ([]byte, error) {
	return nil, errors.New("manifests is unreachable")
}

func TestABranchWhoseDeploymentIsNotLive(t *testing.T) {
	// Only production is published; release/1.4 feeds preview and staging, which
	// are not.
	r := deployed(t, perEnvironment(t), "production")

	w := work(mainRepo)
	w.Ref = "refs/heads/release/1.4"

	o := newOut()
	environments, err := builder(t, r, &checkout{dir: t.TempDir()}, &engine{}, mainRepo).Plan(t.Context(), w, o)
	require.NoError(t, err)
	require.Empty(t, environments, "nothing is built for what nothing runs")
	require.Contains(t, o.text(), "release/1.4 also feeds preview, staging, which nothing has deployed")
	require.Contains(t, o.text(), "release/1.4 feeds no environment, so nothing is built")
}

func TestABranchThatFeedsNoDeploymentBuildsNothing(t *testing.T) {
	r := deployed(t, projectConfig(t, "environments:\n    production:\n        branches: [main]\n", nil), "production")

	w := work(mainRepo)
	w.Ref = "refs/heads/wip"

	o := newOut()
	c := &checkout{dir: t.TempDir()}
	environments, err := builder(t, r, c, &engine{}, mainRepo).Plan(t.Context(), w, o)
	require.NoError(t, err)
	require.Empty(t, environments)
	require.Contains(t, o.text(), "wip feeds no environment, so nothing is built")
	require.False(t, c.released, "and nothing was cloned to find that out")
}

// history is a repository with main at one commit and feature a commit past it.
func history(t *testing.T) (dir string, onMain, offMain string) {
	t.Helper()
	dir = t.TempDir()
	repo, err := gogit.PlainInitWithOptions(dir, &gogit.PlainInitOptions{
		InitOptions: gogit.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)
	commit := func(file string) string {
		require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644))
		_, err := wt.Add(file)
		require.NoError(t, err)
		at, err := wt.Commit(file, &gogit.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1700000000, 0)}})
		require.NoError(t, err)
		return at.String()
	}
	onMain = commit("README")
	require.NoError(t, wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("feature"), Create: true}))
	offMain = commit("FEATURE")
	return dir, onMain, offMain
}

// A TAG FEEDS WHAT TAKES IT: alone, wherever its commit is; with branches, only when
// its commit is on one of them, which the pushed commit's history says.
func TestATagFeedsWhatTakesIt(t *testing.T) {
	r := deployed(t, projectConfig(t, "environments:\n"+
		"    production:\n        branches: [main]\n        tags: ['v[0-9]+']\n"+
		"    nightly:\n        tags: ['nightly-.*']\n", nil), "production", "nightly")
	dir, onMain, offMain := history(t)

	for _, c := range []struct {
		name, ref, commit string
		fed               []string
	}{
		{"a version on main", "refs/tags/v1", onMain, []string{"production"}},
		{"a version off main", "refs/tags/v1", offMain, nil},
		{"a nightly anywhere", "refs/tags/nightly-1", offMain, []string{"nightly"}},
		{"main itself, which production takes only tagged", "refs/heads/main", onMain, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := work(mainRepo)
			w.Ref, w.CommitSHA = c.ref, c.commit
			environments, err := builder(t, r, &checkout{dir: dir}, &engine{}, mainRepo).Plan(t.Context(), w, newOut())
			require.NoError(t, err)
			require.Equal(t, c.fed, environments)
		})
	}

	// A tree that holds no history puts the tag on no branch.
	w := work(mainRepo)
	w.Ref, w.CommitSHA = "refs/tags/v1", onMain
	environments, err := builder(t, r, &checkout{dir: t.TempDir()}, &engine{}, mainRepo).Plan(t.Context(), w, newOut())
	require.NoError(t, err)
	require.Empty(t, environments)

	// And one that cannot be read says which commit it was asked for.
	_, err = builder(t, r, &checkout{err: errors.New("no such ref")}, &engine{}, mainRepo).Plan(t.Context(), w, newOut())
	require.ErrorContains(t, err, "no such ref")
}

func TestAPackagesValuesAreItsBuildsEnvironment(t *testing.T) {
	config := projectConfig(t, everyBranch, map[string]string{
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nwasm: {}\n" +
			"source: services/reserve\noutput: out.wasm\n" +
			"variables:\n    GOPRIVATE:\n        value: github.com/acme/*\n" +
			steps("rust:1.83", "cargo build"),
		// a workload's values are its own, read when it starts, and never the build's
		"function/reserve.yaml": "id: 8c90b87c-bf37-86b5-b34d-1e86b1eeea2b\npackage: reserve-code\n" +
			"execution:\n    call: reserve\n    timeout: 15s\n    memory: 32MB\n" +
			"variables:\n    API_BASE:\n        value: https://api.example.com\n",
	})

	e := &engine{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, config), &checkout{dir: t.TempDir()}, e, mainRepo), work(mainRepo), newOut()))

	specs := e.seen()
	require.Len(t, specs, 1)
	require.Equal(t, map[string]string{"GOPRIVATE": "github.com/acme/*"}, specs[0].Variables)
}

// vaultOf records what a build's vault was asked, and answers.
type vaultOf struct {
	mu    sync.Mutex
	asked []string
	err   error
}

func (v *vaultOf) Secret(_ context.Context, project, environment, secretID string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, project+"/"+environment+"/"+secretID)
	if v.err != nil {
		return "", v.err
	}
	return "sk_live_1", nil
}

// answers is a vault holding values outright.
type answers map[string]string

func (a answers) Read(_ context.Context, label string) ([]byte, error) {
	value, ok := a[label]
	if !ok {
		return nil, vault.ErrNotGranted
	}
	return []byte(value), nil
}

const stripeID = "55802f1c-7404-8477-9634-09040ec30f24"

// A secret is read by the step itself, through the helper, under the package's own
// grant; nothing resolves one into the build's environment.
func TestASecretIsNeverInTheBuildsEnvironment(t *testing.T) {
	e := &engine{}
	secrets := &vaultOf{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, basicFixture), &checkout{dir: source(t)}, e, mainRepo, artifact.WithSecrets(secrets)), work(paylibRepo), newOut()))

	specs := e.seen()
	require.Len(t, specs, 1)
	require.NotContains(t, specs[0].Variables, "GITHUB_TOKEN")
	require.Equal(t, []string{"export GITHUB_TOKEN=$(/.taubyte/secret stripe) && .taubyte/build.sh"}, specs[0].Steps[0].Commands)
	require.Equal(t, []string{"stripe"}, specs[0].Secrets, "the grant, by the label the step reads it with")
	require.Empty(t, secrets.asked, "nothing is read until a step asks")
}

func TestTheBuildsVaultReadsWhatThePackageIsGranted(t *testing.T) {
	e := &engine{}
	secrets := &vaultOf{}
	require.NoError(t, planned(t.Context(), builder(t, deployed(t, basicFixture), &checkout{dir: source(t)}, e, mainRepo, artifact.WithSecrets(secrets)), work(paylibRepo), newOut()))
	v := e.seen()[0].Vault
	require.NotNil(t, v)

	value, err := v.Read(t.Context(), "stripe")
	require.NoError(t, err)
	require.Equal(t, "sk_live_1", string(value))
	require.Equal(t, []string{projectID + "/prod/" + stripeID}, secrets.asked, "by id, in the deployment built")

	// Another secret of the project is not this package's to read.
	_, err = v.Read(t.Context(), "slack")
	require.ErrorIs(t, err, vault.ErrNotGranted)
	require.Len(t, secrets.asked, 1, "a refused label never reaches the secrets service")

	secrets.err = errors.New("no peer answered")
	_, err = v.Read(t.Context(), "stripe")
	require.ErrorContains(t, err, "no peer answered")
}

func TestAGrantChangesTheRecipe(t *testing.T) {
	granted := artifact.Spec{Steps: []artifact.Step{{Name: "b", Image: "go:1.23"}}, Output: "x", Secrets: []string{"stripe"}}
	plain := granted
	plain.Secrets = nil
	require.NotEqual(t, granted.Digest(), plain.Digest())

	// The vault is who answers, not what is built.
	granted.Vault = answers{"stripe": "sk_live_1"}
	again := granted
	again.Vault = nil
	require.Equal(t, granted.Digest(), again.Digest())
}

func TestAGrantedPackageInACloudWithNoSecretsIsRefused(t *testing.T) {
	e := &engine{}
	err := planned(t.Context(), builder(t, deployed(t, basicFixture), &checkout{dir: source(t)}, e, mainRepo), work(paylibRepo), newOut())
	require.ErrorIs(t, err, artifact.ErrNoSecrets)
	require.ErrorContains(t, err, "package/paylib is granted stripe")
	require.Empty(t, e.seen())
}

func TestAnInputIsRefusedByName(t *testing.T) {
	config := projectConfig(t, everyBranch, map[string]string{
		"package/paylib.yaml": "id: e4d2bec8-5f61-814e-bc3c-f51ca5e1ad49\nwasm: {}\n" +
			"source:\n    git: https://github.com/acme/paylib\noutput: paylib.wasm\n" + steps("go:1.23", "make"),
		"package/reserve-code.yaml": "id: 9e8d979a-aea2-8466-a7fb-4f98ebd0071b\nassets: {}\n" +
			"source: services/reserve\noutput: dist\n" +
			"build:\n    inputs:\n        pay:\n            name: paylib\n" +
			"    steps:\n        - name: site\n          image: node:22\n          commands: [npm run build]\n",
	})
	e := &engine{}
	err := planned(t.Context(), builder(t, deployed(t, config), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), newOut())
	require.ErrorIs(t, err, artifact.ErrNotBuiltHere)
	require.ErrorContains(t, err, "package/reserve-code reads other packages' artifacts as inputs")
	require.Empty(t, e.seen())
}

func TestASecretsResolverMustNotBeNil(t *testing.T) {
	_, err := artifact.New(
		artifact.WithManifests(deployed(t, basicFixture)),
		artifact.WithProjects(projects{main: mainRepo}),
		artifact.WithCheckout(&checkout{dir: t.TempDir()}),
		artifact.WithEngine(&engine{}),
		artifact.WithSecrets(nil),
	)
	require.ErrorContains(t, err, "secrets must not be nil")
}

func TestAnUnreadDelegatedBlockIsRefusedByName(t *testing.T) {
	delegated := projectConfig(t, everyBranch, map[string]string{
		"package/paylib.yaml": "id: e4d2bec8-5f61-814e-bc3c-f51ca5e1ad49\nwasm: {}\n" +
			"source:\n    git: https://github.com/acme/paylib\n    branch: main\n    config: taubyte.yaml\noutput: paylib.wasm\n" +
			steps("taubyte/go-wasi:v2", ".taubyte/build.sh"),
	})
	e := &engine{}

	err := planned(t.Context(), builder(t, deployed(t, delegated), &checkout{dir: source(t)}, e, mainRepo), work(paylibRepo), newOut())
	require.ErrorIs(t, err, artifact.ErrUnfilled)
	require.ErrorContains(t, err, `package/paylib names source.config "taubyte.yaml"`)
	require.Empty(t, e.seen())
}

func TestABarePathIsTheMainRepositoryNotACodeRepository(t *testing.T) {
	r := deployed(t, oneEnvironment(t))
	type testCase struct {
		pushed string
		images []string
	}
	for _, c := range []testCase{
		{mainRepo, []string{"rust:1.83"}},
		{"github.com/acme/shop-code", nil},
		{"github.com/acme/another-code", nil},
		{paylibRepo, []string{"taubyte/go-wasi:v2"}},
	} {
		e := &engine{}
		require.NoError(t, planned(t.Context(), builder(t, r, &checkout{dir: source(t)}, e, mainRepo), work(c.pushed), newOut()), c.pushed)
		var images []string
		for _, s := range e.seen() {
			images = append(images, imageOf(s))
		}
		require.Equal(t, c.images, images, c.pushed)
	}
}

func TestABuildTheEngineDeclinesIsReportedUnbuilt(t *testing.T) {
	e := &engine{err: fmt.Errorf("%w: this cloud runs no containers", artifact.ErrNoEngine)}
	o := newOut()

	require.NoError(t, planned(t.Context(), builder(t, deployed(t, oneEnvironment(t)), &checkout{dir: source(t)}, e, mainRepo), work(mainRepo), o))
	require.NotEmpty(t, e.seen())
	require.Empty(t, o.stored())
	require.Contains(t, o.text(), "not built: package/reserve-code for prod")
	require.Contains(t, o.text(), "this cloud runs no containers")
	require.Contains(t, o.text(), "(recipe ", "and every build it was asked for named its recipe")
}
