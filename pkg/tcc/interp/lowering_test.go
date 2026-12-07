package interp_test

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"gotest.tools/v3/assert"
)

// A vocabulary tcc has never heard of: lowering is the interpreter's feature.
func pipelineSchema() (engine.Schema, *engine.Node) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("log", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("log", "Log", "Log", "log"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
		},
			engine.Nested(engine.DefineList("stages", []*engine.Attribute{
				engine.String("name", engine.Required()),
				engine.String("run"),
			})),
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(
				interp.Into("job",
					interp.PerEach("stages"),
					interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("name"))),
					interp.Carries(interp.Concat(interp.Text("stage "), interp.Each("name"))),
					// what runs this stage says so on itself, at a path of its own
					interp.Writes(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("name")),
						interp.On("job", interp.Each("run")), interp.At(interp.Text("runs"))),
					interp.Writes(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Next("name")),
						interp.On("job", interp.Each("run")), interp.At(interp.Text("hands-off-to"))),
				),
				interp.Into("log",
					interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-log"))),
					interp.Carries(interp.Text("what happened")),
				),
			),
		)),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))
	return engine.SchemaDefinition(root), root
}

// Compiled through the interpreter, which keys resources by id; a raw engine
// object keys by filename.
func lowerDoc(t *testing.T, doc string) []interp.Derived { return lowerNamed(t, "build", doc) }

// A resource's name is its filename here, so a rename is a move.
func lowerNamed(t *testing.T, file, doc string) []interp.Derived {
	t.Helper()
	project, root := pipelineSchema()

	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, afero.WriteFile(fs, "/pipeline/"+file+".yaml", []byte(doc), 0o644))

	c, err := interp.New(project, root, interp.WithVirtual(fs, "/"),
		interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"}))
	assert.NilError(t, err)
	// Authored: a plan is what the written config becomes.
	obj, _, err := c.Authored(context.Background())
	assert.NilError(t, err)
	return interp.LoweringPlan(root, obj.Flat())
}

func TestLoweringPlan(t *testing.T) {
	plan := lowerDoc(t, "id: one\nname: build\nstages:\n    - name: compile\n      run: cc\n    - name: test\n      run: ct\n")

	assert.Equal(t, len(plan), 3)
	assert.Equal(t, plan[0].Kind+"/"+plan[0].Name, "job/build-compile")
	assert.Equal(t, plan[0].Of, "pipeline/build")
	assert.Equal(t, plan[0].Why, "stage compile")
	assert.Equal(t, plan[1].Kind+"/"+plan[1].Name, "job/build-test")
	assert.Equal(t, plan[2].Kind+"/"+plan[2].Name, "log/build-log", "one per resource, not per element")
}

func TestLoweringWrites(t *testing.T) {
	plan := lowerDoc(t, "id: one\nname: build\nstages:\n    - name: compile\n      run: cc\n    - name: bare\n")

	compile, bare := byName(t, plan, "build-compile"), byName(t, plan, "build-bare")

	// both writes land on what RUNS this stage: this one's name, and the next one's
	assert.Equal(t, len(compile.Writes), 2)
	assert.Equal(t, compile.Writes[0].On.Kind+"/"+compile.Writes[0].On.Name, "job/cc")
	assert.DeepEqual(t, compile.Writes[0].Path, []string{"runs"})
	assert.Equal(t, compile.Writes[0].Value, "build-compile")
	assert.Equal(t, compile.Writes[1].Value, "build-bare", "chains to the next element")

	// `bare` has no `run`, so neither write can be addressed — and a half-written value
	// is worse than none, so both are dropped rather than emitted as "{each.run}".
	assert.Equal(t, len(bare.Writes), 0, "no run, and nothing after it: both unfillable, both dropped")
}

func byName(t *testing.T, plan []interp.Derived, name string) interp.Derived {
	t.Helper()
	for _, d := range plan {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("no derived resource named %q in %v", name, plan)
	return interp.Derived{}
}

func TestLoweringPlanIsStable(t *testing.T) {
	const doc = "id: one\nname: build\nstages:\n    - name: b\n    - name: a\n"
	first, second := lowerDoc(t, doc), lowerDoc(t, doc)
	assert.DeepEqual(t, first, second)
	assert.Equal(t, first[0].Name, "build-a", "sorted, so a map's iteration order cannot leak in")
}

func TestCheckLowerings(t *testing.T) {
	_, root := pipelineSchema()
	assert.Equal(t, len(interp.CheckLowerings(root)), 0)

	bad := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{engine.String("id")},
			interp.Lowers(
				interp.Into("nonesuch", interp.Named(interp.Text("x"))),
				interp.Into("pipeline"),
			))),
	).With(engine.Identity("id", "name"))
	problems := interp.CheckLowerings(bad)
	assert.Equal(t, len(problems), 3, "got %v", problems)
	assert.Equal(t, problems[0], "lowering into nonesuch, which is not a kind")
	assert.Equal(t, problems[1], "lowering into pipeline produces no name")
	// A kind lowering into itself: the runtime cap stops the hang but returns a
	// silently short plan.
	assert.Equal(t, problems[2], "lowerings cycle: pipeline -> pipeline")
}

func TestNoLoweringDeclared(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{engine.String("id")})),
	).With(engine.Identity("id", "name"))
	assert.Assert(t, !interp.UsesLowering(root))
	assert.Equal(t, len(interp.LoweringPlan(root, map[string]any{})), 0)
}

func TestLoweringChainsToTheNextElement(t *testing.T) {
	plan := lowerDoc(t, "id: one\nname: build\nstages:\n    - name: compile\n      run: cc\n    - name: test\n      run: ct\n    - name: ship\n      run: cs\n")

	next := func(name string) string {
		for _, w := range byName(t, plan, name).Writes {
			if len(w.Path) == 1 && w.Path[0] == "hands-off-to" {
				return w.Value
			}
		}
		return ""
	}
	assert.Equal(t, next("build-compile"), "build-test")
	assert.Equal(t, next("build-test"), "build-ship")
	assert.Equal(t, next("build-ship"), "", "the last element has no next, and that is where the chain ends")
}

func TestCheckLoweringsRefusesAnUnbuildableResource(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("worker", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("call", engine.Required()),
			engine.String("mem", engine.Required(), engine.Default("32MB")),
		}, engine.Resource("worker", "Worker", "Worker", "worker"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{engine.String("id")},
			interp.Lowers(interp.Into("worker", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-w"))))))),
	).With(engine.Identity("id", "name"))

	problems := interp.CheckLowerings(root)
	assert.Equal(t, len(problems), 1, "got %v", problems)
	assert.Equal(t, problems[0], "lowering into worker leaves call unset, which that kind requires")

	// setting it satisfies the check; a field with a default or one the platform
	// generates never needed setting
	ok := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("worker", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("call", engine.Required()),
			engine.String("mem", engine.Required(), engine.Default("32MB")),
		}, engine.Resource("worker", "Worker", "Worker", "worker"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{engine.String("id")},
			interp.Lowers(interp.Into("worker", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-w"))), interp.Sets("call", interp.Text("run")))))),
	).With(engine.Identity("id", "name"))
	assert.Equal(t, len(interp.CheckLowerings(ok)), 0, "got %v", interp.CheckLowerings(ok))
}

func TestLoweringWritesIntoSomethingElse(t *testing.T) {
	plan := lowerDoc(t, "id: one\nname: build\nstages:\n    - name: compile\n      run: cc\n    - name: test\n      run: ct\n")

	compile := byName(t, plan, "build-compile")
	assert.Equal(t, len(compile.Writes), 2)
	for _, w := range compile.Writes {
		assert.Equal(t, w.On.Kind+"/"+w.On.Name, "job/cc",
			"both are written into what ran the stage, not into the stage's own resource")
	}
}

func TestLoweringSaysWhereTheValueGoes(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("runs"),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id"), engine.String("name"),
		},
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(interp.Into("job", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-j"))),
				// written into THIS one: it is this one's to carry
				interp.Writes(interp.Text("a"), interp.At(interp.Text("runs"))),
				// written into something else: it lands on that, not here
				interp.Writes(interp.Text("b"), interp.On("job", interp.Text("b")), interp.At(interp.Text("runs"))),
			)),
		)),
	).With(engine.Identity("id", "name"))

	plan := interp.LoweringPlan(root, map[string]any{
		"pipeline": map[string]any{"x": map[string]any{"name": "x"}},
	})
	assert.Equal(t, len(plan), 1)
	assert.Equal(t, len(plan[0].Writes), 2)

	var own, elsewhere int
	for _, w := range plan[0].Writes {
		if w.On.Kind == "" {
			own++
			assert.Equal(t, w.Value, "a")
			continue
		}
		elsewhere++
		assert.Equal(t, w.On.Kind+"/"+w.On.Name, "job/b")
	}
	assert.Equal(t, own, 1)
	assert.Equal(t, elsewhere, 1)
}

func TestDerivedIDIsDeterministic(t *testing.T) {
	const doc = "id: one\nname: build\nstages:\n    - name: compile\n      run: cc\n"
	first, second := lowerDoc(t, doc), lowerDoc(t, doc)
	assert.Equal(t, first[0].ID, second[0].ID)
	assert.Assert(t, first[0].ID != "", "a derived resource with no id cannot be stored")
	assert.Assert(t, uuid.Validate(first[0].ID) == nil, "same shape as a minted id: %s", first[0].ID)

	// it hangs off the SOURCE's id, so renaming the source does not re-key what it
	// produced — the name it PRODUCES changes, the identity does not
	renamed := lowerNamed(t, "renamed", doc)
	assert.Equal(t, byName(t, renamed, "renamed-compile").ID, first[0].ID)

	// ...and two different sources never collide, however alike their parts are
	other := lowerDoc(t, "id: two\nname: build\nstages:\n    - name: compile\n      run: cc\n")
	assert.Assert(t, other[0].ID != first[0].ID)

	// the part is part of it, so two steps of one workflow are two resources
	pair := lowerDoc(t, "id: one\nname: build\nstages:\n    - name: a\n      run: cc\n    - name: b\n      run: cc\n")
	assert.Assert(t, byName(t, pair, "build-a").ID != byName(t, pair, "build-b").ID)
}

func TestCheckLoweringsRefusesAnInputThatDoesNotExist(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id"), engine.String("name"),
		},
			engine.Nested(engine.DefineList("stages", []*engine.Attribute{
				engine.String("name"), engine.Int("attempts"),
			})),
			interp.Lowers(interp.Into("job",
				interp.PerEach("stages"),
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("name"))),
				interp.Sets("tries", interp.Each("attemps")),                       // a typo
				interp.Writes(interp.Next("nmae"), interp.At(interp.Text("runs"))), // and another
			)),
		)),
	).With(engine.Identity("id", "name"))

	problems := interp.CheckLowerings(root)
	assert.Equal(t, len(problems), 2, "got %v", problems)
	assert.Assert(t, strings.Contains(problems[0], "{each.attemps}"), problems[0])
	assert.Assert(t, strings.Contains(problems[1], "{each.next.nmae}"), problems[1])

	// what the shell really has is accepted, on the resource and on its elements
	ok := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id"), engine.String("name"),
		},
			engine.Nested(engine.DefineList("stages", []*engine.Attribute{
				engine.String("name"), engine.Int("attempts"),
			})),
			interp.Lowers(interp.Into("job",
				interp.PerEach("stages"),
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("name"))),
				interp.Sets("tries", interp.Each("attempts")),
				interp.Writes(interp.Next("name"), interp.At(interp.Text("runs"))),
			)),
		)),
	)
	assert.Equal(t, len(interp.CheckLowerings(ok)), 0, "got %v", interp.CheckLowerings(ok))
}

func TestLowerableTakesBeforeAndAfterShapes(t *testing.T) {
	jobs := engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{engine.String("id")}))
	build := func(after *engine.Node) *engine.Node {
		before := engine.DefineIter([]*engine.Attribute{engine.String("id")},
			interp.Lowers(interp.Into("job", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-run"))))))
		return engine.Root([]*engine.Attribute{engine.String("id")}, jobs,
			engine.DefineGroup("pipeline", interp.Lowerable(before, after))).
			With(engine.Identity("id", "name"))
	}

	valid := engine.DefineIterGroup([]*engine.Attribute{engine.String("id")}, jobs).With(engine.Leaf("scope"))
	assert.DeepEqual(t, interp.CheckLowerings(build(valid)), []string(nil))
	assert.DeepEqual(t, interp.CheckLowerings(build(engine.DefineIter([]*engine.Attribute{engine.String("id")}))),
		[]string{"a lowered shape is not a group, so it cannot hold resources of its own"})
	assert.DeepEqual(t, interp.CheckLowerings(build(engine.DefineIterGroup([]*engine.Attribute{engine.String("id")}))),
		[]string{"a lowered shape holds no resources of its own, so nothing could be placed in it"})
}

// A kind that Lowers, compiled, is a container over its own children and every group it
// produces but its own, keeping its fields in the root's leaf; a kind that lowers into
// nothing is left as it is.
func TestLowersToContainersDerivesTheCompiledShape(t *testing.T) {
	steps := engine.DefineList("steps", []*engine.Attribute{engine.String("name")})
	pipeline := engine.DefineIter([]*engine.Attribute{engine.String("id"), engine.String("name")},
		engine.Nested(steps),
		interp.Lowers(
			interp.Into("job", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-run")))),
			interp.Into("pipeline", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-next")))),
			interp.Into("job", interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-again")))),
		))
	jobIter := engine.DefineIter([]*engine.Attribute{engine.String("id")})
	jobs := engine.DefineGroup("job", jobIter)
	root := engine.Root([]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("pipeline", pipeline), jobs, engine.DefineGroup("other", engine.DefineIter(nil))).
		With(engine.Identity("id", "name"), interp.LowersToContainers("scope"))

	lowered := engine.KindOf(interp.LoweredRoot(root).Children, "pipeline")
	assert.Assert(t, lowered.Group)
	assert.Assert(t, lowered.Nested)
	assert.Equal(t, engine.LeafOf(lowered), "scope")
	assert.Equal(t, len(lowered.Attributes), 2)
	assert.Equal(t, len(lowered.Children), 2)
	assert.Equal(t, lowered.Children[0], steps)
	assert.Equal(t, lowered.Children[1].Match, jobs.Match)
	assert.Equal(t, len(interp.LoweringsOf(lowered)), 3, "the kind keeps what it is")

	assert.Equal(t, engine.KindOf(root.Children, "pipeline"), pipeline, "the authored shape stays at its key")
	assert.Equal(t, engine.KindOf(interp.LoweredRoot(root).Children, "job"), jobIter)
	assert.Assert(t, interp.UsesLoweringScopes(root))
	assert.Assert(t, !interp.UsesLoweringScopes(engine.Root(nil, jobs).With(interp.LowersToContainers("scope"))))
}

func TestLowerableProducesAScope(t *testing.T) {
	after := engine.DefineIterGroup([]*engine.Attribute{
		engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		engine.String("name"), engine.String("runner"),
	},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job")))).
		With(engine.Leaf("scope"))

	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("feeds"),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", interp.Lowerable(engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
			engine.String("runner"),
		},
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(interp.Into("job",
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-run"))),
				interp.Carries(interp.Text("the work")),
				// a value into a resource OUTSIDE the produced scope, which therefore has
				// to say where the produced one is; the runner is the author's path,
				// read from where they wrote it
				interp.Writes(interp.Scope(), interp.On("job", interp.Rooted(interp.Attr("runner"))), interp.At(interp.Text("feeds"))),
			))), after)),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))

	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, afero.WriteFile(fs, "/pipeline/build.yaml", []byte("id: one\nrunner: worker\n"), 0o644))
	assert.NilError(t, afero.WriteFile(fs, "/job/worker.yaml", []byte("id: two\n"), 0o644))

	c, err := interp.New(engine.SchemaDefinition(root), root, interp.WithVirtual(fs, "/"),
		interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml", Scope: "{kind}/{name}"}))
	assert.NilError(t, err)

	authored, _, err := c.Authored(context.Background())
	assert.NilError(t, err)
	plan := interp.LoweringPlan(root, authored.Flat())
	assert.Equal(t, len(plan), 1, "only the job is produced: %v", plan)

	job := byName(t, plan, "build-run")
	assert.Equal(t, job.Scope, "build", "what a pipeline becomes lives inside it")
	assert.Equal(t, len(job.Writes), 1)
	assert.Equal(t, job.Writes[0].Value, "/build", "{scope} is absolute, so it reads the same from anywhere")

	// and it COMPILES: the produced scope is loaded by the definition the vocabulary
	// handed over, and the produced job is in it
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	flat, _ := obj.Flat()[interp.ProjectKey].(map[string]any)
	scopes, _ := flat["pipeline"].(map[string]any)
	assert.Equal(t, len(scopes), 1, "the produced scope is not in the object: %v", flat)
	for id, v := range scopes {
		assert.Equal(t, id, "one", "the source's authored id is the scope id")
		one, _ := v.(map[string]any)
		assert.Equal(t, one["name"], "build")
		jobs, _ := one["job"].(map[string]any)
		assert.Equal(t, len(jobs), 1, "the produced job is not inside the scope: %v", one)
	}
	// the write landed on the job somebody DID write, outside that scope
	outer, _ := flat["job"].(map[string]any)
	assert.Equal(t, len(outer), 1)
	for _, v := range outer {
		one, _ := v.(map[string]any)
		assert.Equal(t, one["feeds"], "/build")
	}
}

func TestLoweringNeverWritesTheDiagnosticForm(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("note"), engine.String("note2"), engine.Float("factor"),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
		},
			engine.Nested(engine.DefineList("stages", []*engine.Attribute{
				engine.String("name", engine.Required()),
				engine.String("outcome", engine.Default("failed")),
				engine.Float("weight", engine.Default(2.5)),
				engine.String("nodefault"),
			})),
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(interp.Into("job",
				interp.PerEach("stages"),
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("name"))),
				interp.Carries(interp.Concat(interp.Text("stage "), interp.Each("name"))),
				interp.Sets("note", interp.Each("outcome")),
				interp.Sets("factor", interp.Each("weight")),
				interp.Sets("note2", interp.Each("nodefault")), // nothing behind it
			)),
		)),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))

	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, afero.WriteFile(fs, "/pipeline/build.yaml",
		[]byte("id: one\nstages:\n    - name: compile\n"), 0o644))

	c, err := interp.New(engine.SchemaDefinition(root), root, interp.WithVirtual(fs, "/"),
		interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"}))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)

	// POSITIVELY: nothing anywhere in the compiled object is a printed term. Asserting
	// that one field is absent would pass again the day a second field leaks.
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch t2 := v.(type) {
		case map[string]any:
			for k, child := range t2 {
				walk(path+"/"+k, child)
			}
		case []any:
			for i, child := range t2 {
				walk(path+"/"+strconv.Itoa(i), child)
			}
		case []string:
			for i, s := range t2 {
				walk(path+"/"+strconv.Itoa(i), s)
			}
		case string:
			assert.Assert(t, !strings.Contains(t2, "{"),
				"a printed term escaped into the compiled object at %s: %q", path, t2)
		}
	}
	walk("", obj.Flat())

	// and the fields that DID have something behind them are all there, in wire form
	plan := interp.LoweringPlan(root, obj.Flat())
	assert.Equal(t, len(plan), 1, "%v", plan)
	assert.DeepEqual(t, plan[0].Fields, map[string]any{"note": "failed", "factor": "2.5"})
}

func TestALoweringWhoseNameCannotBeFilledIsRefused(t *testing.T) {
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
		},
			engine.Nested(engine.DefineList("stages", []*engine.Attribute{
				engine.String("name", engine.Required()),
				engine.String("label"), // optional, and the name reads it
			})),
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(interp.Into("job",
				interp.PerEach("stages"),
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-"), interp.Each("label"))),
			)),
		)),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))

	compile := func(stages string) error {
		fs := afero.NewMemMapFs()
		assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("id: root\n"), 0o644))
		assert.NilError(t, afero.WriteFile(fs, "/pipeline/build.yaml", []byte("id: one\nstages:\n"+stages), 0o644))
		c, err := interp.New(engine.SchemaDefinition(root), root, interp.WithVirtual(fs, "/"),
			interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"}))
		assert.NilError(t, err)
		_, _, err = c.Compile(context.Background())
		return err
	}

	err := compile("    - name: compile\n")
	assert.Assert(t, err != nil, "a job addressed build-{each.label} was produced anyway")
	assert.Assert(t, strings.Contains(err.Error(), "pipeline/build (stages/0)"), err)
	assert.Assert(t, strings.Contains(err.Error(), "job"), err)
	assert.Assert(t, !strings.Contains(err.Error(), "{each."), "the message is prose, not the leak itself: %v", err)

	// with something behind it, the same lowering compiles
	assert.NilError(t, compile("    - name: compile\n      label: cc\n"))
}

func TestALoweredSchemaGivenIsTheOneTheSecondPassReads(t *testing.T) {
	project, root := pipelineSchema()
	compile := func(opts ...interp.Option) map[string]any {
		fs := afero.NewMemMapFs()
		assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte("id: root\n"), 0o644))
		assert.NilError(t, afero.WriteFile(fs, "/pipeline/build.yaml", []byte("id: one\nname: build\nstages:\n    - name: compile\n"), 0o644))
		c, err := interp.New(project, root, append([]interp.Option{interp.WithVirtual(fs, "/"),
			interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"})}, opts...)...)
		assert.NilError(t, err)
		obj, _, err := c.Compile(context.Background())
		assert.NilError(t, err)
		return obj.Flat()
	}
	lowered := interp.LoweredRoot(root)
	given := compile(interp.WithLowered(engine.SchemaDefinition(lowered), lowered))
	assert.DeepEqual(t, given, compile())
	assert.Assert(t, len(interp.LoweredOf(given).Resources) > 0)
}

func TestAuthoredAndCompiledAnswersAsTwoReadsDo(t *testing.T) {
	project, root := pipelineSchema()
	compiler := func(files map[string]string, opts ...interp.Option) *interp.Compiler {
		fs := afero.NewMemMapFs()
		for path, body := range files {
			assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
		}
		c, err := interp.New(project, root, append([]interp.Option{interp.WithVirtual(fs, "/"),
			interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml"})}, opts...)...)
		assert.NilError(t, err)
		return c
	}
	files := map[string]string{
		"/project.yaml":        "id: root\n",
		"/pipeline/build.yaml": "id: one\nname: build\nstages:\n    - name: compile\n    - name: test\n",
		"/job/other.yaml":      "id: other\n",
	}

	authored, compiled, validations, err := compiler(files).AuthoredAndCompiled(context.Background())
	assert.NilError(t, err)

	twice := compiler(files, interp.WithSeparatePasses())
	wantAuthored, wantValidations, err := twice.Authored(context.Background())
	assert.NilError(t, err)
	wantCompiled, _, err := compiler(files, interp.WithSeparatePasses()).Compile(context.Background())
	assert.NilError(t, err)

	assert.DeepEqual(t, authored.Flat(), wantAuthored.Flat())
	assert.DeepEqual(t, compiled.Flat(), wantCompiled.Flat())
	assert.DeepEqual(t, validations, wantValidations)
	assert.Assert(t, len(interp.LoweredOf(compiled.Flat()).Resources) > 0)

	files["/pipeline/build.yaml"] = "id: one\nname: [build\n"
	_, _, _, err = compiler(files).AuthoredAndCompiled(context.Background())
	assert.Assert(t, err != nil)

	// a lowering refused is refused here too
	files["/pipeline/build.yaml"] = "id: one\nname: build\nstages:\n    - name: compile\n"
	files["/job/build-compile.yaml"] = "id: taken\n"
	_, _, err = compiler(files).Compile(context.Background())
	assert.Assert(t, err != nil)
	_, _, _, err = compiler(files).AuthoredAndCompiled(context.Background())
	assert.Assert(t, err != nil)
}

// A path a lowering carries is the one rule everywhere: Rooted makes it absolute and
// Base keeps its name, whether the author wrote it or the compile turned a reference
// into an id, and a reference set on what is produced is spelled from where that is.
func TestALoweredPathIsReadFromWhereItWasWritten(t *testing.T) {
	job := func() *engine.Node {
		return engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
		}, engine.Resource("job", "Job", "Job", "job"))
	}
	root := engine.Root(
		[]*engine.Attribute{engine.String("id")},
		engine.DefineGroup("job", job()),
		engine.DefineGroup("note", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)),
			engine.String("of", engine.Ref("job")),
			engine.String("path"), engine.String("base"), engine.String("written"), engine.String("named"),
		}, engine.Resource("note", "Note", "Note", "note"))),
		engine.DefineGroup("pipeline", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("name"),
			engine.String("uses", engine.Ref("job")),
			engine.String("alias"),
		},
			engine.Resource("pipeline", "Pipeline", "Pipeline", "pipeline"),
			interp.Lowers(interp.Into("note",
				interp.Named(interp.Concat(interp.Attr("name"), interp.Text("-note"))),
				interp.Carries(interp.Text("what the pipeline uses")),
				interp.Sets("of", interp.Attr("uses")),
				interp.Sets("path", interp.Rooted(interp.Attr("uses"))),
				interp.Sets("base", interp.Base(interp.Attr("uses"))),
				interp.Sets("written", interp.Rooted(interp.Attr("alias"))),
				interp.Sets("named", interp.Base(interp.Attr("alias"))),
			)))),
		engine.DefineGroup("app", engine.DefineIterGroup([]*engine.Attribute{
			engine.String("id", engine.Required()), engine.String("name"),
		}, engine.DefineGroup("job", job())).With(engine.Leaf("meta"))),
	).With(engine.Leaf("project"), engine.Identity("id", "name"))

	fs := afero.NewMemMapFs()
	for path, body := range map[string]string{
		"/project.yaml":             "id: root\n",
		"/app/zone/meta.yaml":       "id: A1\n",
		"/app/zone/job/worker.yaml": "id: J1\n",
		"/pipeline/build.yaml":      "id: P1\nuses: /zone/worker\nalias: zone/worker\n",
	} {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(body), 0o644))
	}
	c, err := interp.New(engine.SchemaDefinition(root), root, interp.WithVirtual(fs, "/"),
		interp.WithLayout(interp.Layout{Resource: "{kind}/{name}.yaml", Scope: "{kind}/{name}"}))
	assert.NilError(t, err)
	authored, _, err := c.Authored(context.Background())
	assert.NilError(t, err)

	note := byName(t, interp.LoweringPlan(root, authored.Flat()), "build-note")
	assert.DeepEqual(t, note.Fields, map[string]any{
		"of":      "zone/worker",
		"path":    "/zone/worker",
		"base":    "worker",
		"written": "/zone/worker",
		"named":   "worker",
	})
}
