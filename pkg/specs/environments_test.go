package specs_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// loadFixture compiles a fixture AS ONE DEPLOYMENT sees it, which is what the
// manifests holds — so what these tests read back is what a consumer reads back.
func loadFixture(t testing.TB, dir, environment, branch string) *specs.Project {
	t.Helper()

	options := []schema.Option{schema.WithLocal(dir), schema.WithBranch(branch), schema.WithProject("shop")}
	declared, err := schema.EnvironmentsOf(fsys.Dir(dir), "/")
	require.NoError(t, err)
	if environment != "" {
		options = append(options,
			schema.WithEnvironments(schema.EnvironmentNames(declared)...),
			schema.WithEnvironment(environment))
	}

	c, err := schema.New(options...)
	require.NoError(t, err)

	obj, _, err := c.Compile(context.Background())
	require.NoError(t, err)

	p, err := specs.Load(publish(t, obj))
	require.NoError(t, err)
	return p
}

const (
	basicFixture = "../tcc/taubyte/v2/fixtures/basic"
	envsFixture  = "../tcc/taubyte/v2/fixtures/environments"
)

func TestABranchResolvesToItsDeploymentsFromTheCompiledObject(t *testing.T) {
	p := loadFixture(t, envsFixture, "production", "main")

	names := func(branch string) []string { return p.Deployments(schema.Push{Branch: branch}) }

	// main feeds production AND the shadow written inside it.
	require.Equal(t, []string{"preview", "production", "ab"}, names("main"))
	require.Equal(t, []string{"preview", "production"}, names("master"))
	require.Equal(t, []string{"preview", "staging"}, names("release/1.4"))
	require.Equal(t, []string{"preview"}, names("feature/checkout"))

	// The table itself reads back whole, nesting included.
	table := p.Environments()
	require.Len(t, table, 3)

	byName := map[string]int{}
	for i, e := range table {
		byName[e.Name] = i
	}
	production := table[byName["production"]]
	require.Equal(t, []string{"main", "master"}, production.Branches)
	require.Equal(t, []string{"region-1", "region-2"}, production.Regions)
	require.Len(t, production.Shadows, 1)
	require.Equal(t, "ab", production.Shadows[0].Name)
	require.Equal(t, "production", production.Shadows[0].Of)

	// A shadow places no state of its own: it runs over its parent's.
	require.Empty(t, production.Shadows[0].Regions)
}

func TestOneEnvironmentFedByEveryBranch(t *testing.T) {
	p := loadFixture(t, basicFixture, "", "main")
	require.Len(t, p.Environments(), 1)
	require.Equal(t, []string{"prod"}, p.Deployments(schema.Push{Branch: "main"}))
	require.Equal(t, []string{"prod"}, p.Deployments(schema.Push{Branch: "feature/x"}))
}

// A TAG FORMAT READS BACK off the compiled object, as the plan of a code push reads
// it: the environment table is in every published deployment.
func TestATagFormatReadsBackFromTheCompiledObject(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project.yaml"), []byte("name: tagged\nenvironments:\n"+
		"    production:\n        branches: [main]\n        tags: ['v[0-9]+']\n"+
		"        shadows:\n            canary:\n                tags: ['rc[0-9]+']\n"), 0o644))
	p := loadFixture(t, dir, "production", "v1")

	table := p.Environments()
	require.Len(t, table, 1)
	require.Equal(t, []string{"v[0-9]+"}, table[0].Tags)
	require.Equal(t, []string{"rc[0-9]+"}, table[0].Shadows[0].Tags)
	require.Equal(t, []string{"production"}, p.Deployments(schema.Push{Tag: "v1", On: []string{"main"}}))
	require.Equal(t, []string{"canary"}, p.Deployments(schema.Push{Tag: "rc1"}))
	require.Empty(t, p.Deployments(schema.Push{Branch: "main"}))
}
