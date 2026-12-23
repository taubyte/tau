package schema_test

import (
	"context"
	"testing"

	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/pkg/fsys"
	tccsession "github.com/taubyte/tau/pkg/tcc/session"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// releases is a table fed three ways: production by a version tag on main, nightly
// by a tag alone, preview by any branch.
const releases = `name: p
environments:
    production:
        branches: [main]
        tags: ['v[0-9]+\.[0-9]+\.[0-9]+']
        shadows:
            canary:
                tags: ['v[0-9]+\.[0-9]+\.[0-9]+-rc[0-9]+']
    nightly:
        tags: ['nightly-[0-9]{8}']
    preview:
        branches: ['*']
`

func projectOf(t *testing.T, doc string) fsys.FS {
	t.Helper()
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/project.yaml", []byte(doc), 0o644))
	return fs
}

func tableOf(t *testing.T, doc string) []schema.Environment {
	t.Helper()
	envs, err := schema.EnvironmentsOf(projectOf(t, doc), "/")
	assert.NilError(t, err)
	return envs
}

func TestTheTableReadsTagsBesideBranches(t *testing.T) {
	at := byName(tableOf(t, releases))
	assert.DeepEqual(t, at["production"].Branches, []string{"main"})
	assert.DeepEqual(t, at["production"].Tags, []string{`v[0-9]+\.[0-9]+\.[0-9]+`})
	assert.DeepEqual(t, at["production"].Shadows[0].Tags, []string{`v[0-9]+\.[0-9]+\.[0-9]+-rc[0-9]+`})
	assert.Equal(t, len(at["nightly"].Branches), 0)
	assert.DeepEqual(t, at["nightly"].Tags, []string{`nightly-[0-9]{8}`})

	// And as a compiled object carries it.
	got := byName(schema.EnvironmentsIn(map[string]any{"environments": map[string]any{
		"nightly": map[string]any{"tags": []any{"nightly-.*"}},
	}}))
	assert.DeepEqual(t, got["nightly"].Tags, []string{"nightly-.*"})
}

func TestEachEnvironmentIsFedByWhatItDeclares(t *testing.T) {
	envs := tableOf(t, releases)
	tag := func(name string, on ...string) schema.Push { return schema.Push{Tag: name, On: on} }

	for _, c := range []struct {
		name string
		push schema.Push
		fed  []string
	}{
		// A branch feeds only what takes branches and no tags: production takes
		// a tag on main, not main itself.
		{"a branch", schema.Push{Branch: "main"}, []string{"preview"}},
		// Branches and tags is an AND: a version tag whose commit is on main.
		{"a version on main", tag("v1.2.3", "main"), []string{"production"}},
		{"a version off main", tag("v1.2.3", "feature/x"), nil},
		{"a version on no branch", tag("v1.2.3"), nil},
		// Tags alone is just that: the tag, wherever its commit is.
		{"a nightly anywhere", tag("nightly-20261222"), []string{"nightly"}},
		// The whole tag matches, never a part of it.
		{"a version with a suffix", tag("v1.2.3-beta", "main"), nil},
		{"a nightly with a prefix", tag("old-nightly-20261222"), nil},
		{"a shadow's own format", tag("v1.2.3-rc1", "main"), []string{"canary"}},
		{"a tag in no format", tag("random", "main"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			assert.DeepEqual(t, schema.DeploymentNames(envs, c.push), c.fed)
		})
	}
}

func TestATagIsCheckedAgainstTheBranchesOfWhatTakesIt(t *testing.T) {
	envs := tableOf(t, releases)
	assert.DeepEqual(t, schema.TagBranches(envs, schema.Push{Tag: "v1.2.3"}), []string{"main"})
	// The shadow takes its tag on no branch, so there is nothing to check it against.
	assert.Assert(t, schema.TagBranches(envs, schema.Push{Tag: "v1.2.3-rc1"}) == nil)
	assert.Assert(t, schema.TagBranches(envs, schema.Push{Tag: "nightly-20261222"}) == nil)
	assert.Assert(t, schema.TagBranches(envs, schema.Push{Branch: "main"}) == nil)

	// Globs that two deployments share are named once, in order.
	shared := tableOf(t, `name: p
environments:
    a:
        branches: [main, 'release/*']
        tags: ['v.*']
    b:
        branches: [main]
        tags: ['v1.*']
`)
	assert.DeepEqual(t, schema.TagBranches(shared, schema.Push{Tag: "v1.0"}), []string{"main", "release/*"})
}

func TestAPushIsReadOffItsRef(t *testing.T) {
	for ref, want := range map[string]schema.Push{
		"refs/heads/main":         {Branch: "main"},
		"refs/heads/release/1.4":  {Branch: "release/1.4"},
		"refs/tags/v1.2.3":        {Tag: "v1.2.3"},
		"refs/tags/release/2026a": {Tag: "release/2026a"},
	} {
		got, ok := schema.PushOf(ref)
		assert.Assert(t, ok, ref)
		assert.DeepEqual(t, got, want)
	}
	for _, ref := range []string{"", "main", "refs/heads/", "refs/tags/", "refs/pull/1/head"} {
		_, ok := schema.PushOf(ref)
		assert.Assert(t, !ok, "%q is neither a branch nor a tag", ref)
	}

	assert.Equal(t, schema.Push{Branch: "main"}.Name(), "main")
	assert.Equal(t, schema.Push{Tag: "v1"}.Name(), "v1")
}

func TestATagFormatMatchesTheWholeTag(t *testing.T) {
	assert.Assert(t, schema.MatchTag(`v[0-9]+`, "v12"))
	assert.Assert(t, !schema.MatchTag(`v[0-9]+`, "v12a"))
	assert.Assert(t, !schema.MatchTag(`v[0-9]+`, "av12"))
	// An alternation is grouped, so its anchors hold for every branch of it.
	assert.Assert(t, schema.MatchTag(`a|b`, "b"))
	assert.Assert(t, !schema.MatchTag(`a|b`, "ab"))
	// A format that is not one, and an empty one, match nothing.
	assert.Assert(t, !schema.MatchTag(`v[`, "v["))
	assert.Assert(t, !schema.MatchTag(``, ""))
}

// A DEPLOYMENT NOTHING FEEDS is refused wherever the table is read: by a plan, and
// by a session's compile, which reads the whole table to declare it.
func TestADeploymentNothingFeedsIsRefused(t *testing.T) {
	for name, doc := range map[string]string{
		"a deployment": "name: p\nenvironments:\n    production:\n        regions: [region-1]\n",
		"a shadow":     "name: p\nenvironments:\n    production:\n        branches: [main]\n        shadows:\n            ab: {}\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := schema.EnvironmentsOf(projectOf(t, doc), "/")
			assert.ErrorContains(t, err, "is fed by no branch and no tag")

			s, err := schema.AdoptSession(projectOf(t, doc))
			assert.NilError(t, err)
			_, _, err = s.Compile(context.Background(), tccsession.CompileOptions{RootID: testProject})
			assert.ErrorContains(t, err, "is fed by no branch and no tag")
		})
	}
}

// A TAG FORMAT THAT IS NO REGULAR EXPRESSION is refused by its attribute when the
// deployment compiles, and by the table as a plan reads it.
func TestATagFormatThatIsNoRegularExpressionIsRefused(t *testing.T) {
	for format, says := range map[string]string{"v[": `tag format "v["`, "": `tag format "": a tag format is empty`} {
		doc := "name: p\nenvironments:\n    production:\n        tags: ['" + format + "']\n"
		c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(projectOf(t, doc), "/"),
			schema.WithEnvironments("production"), schema.WithEnvironment("production"))
		assert.NilError(t, err)
		_, _, err = c.Compile(context.Background())
		assert.ErrorContains(t, err, says)

		_, err = schema.EnvironmentsOf(projectOf(t, doc), "/")
		assert.ErrorContains(t, err, "environment production: "+says)
	}
}
