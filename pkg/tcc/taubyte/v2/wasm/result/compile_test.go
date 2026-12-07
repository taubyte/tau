package result_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/wasm/result"
	"gotest.tools/v3/assert"
)

func compile(t *testing.T, cut result.Cut) *result.CompileResult {
	out, err := result.Compile(memFs(t, files(t)), "main", schema.UnissuedProject, cut)
	assert.NilError(t, err)
	return out
}

func TestCompileAnswersEveryKey(t *testing.T) {
	out := compile(t, result.NoRegions{})
	body, err := json.Marshal(out)
	assert.NilError(t, err)
	var keyed map[string]any
	assert.NilError(t, json.Unmarshal(body, &keyed))
	for _, key := range []string{"object", "indexes", "findings", "loweredFiles", "lowered",
		"names", "resources", "scopes", "relations", "views", "validations"} {
		_, ok := keyed[key]
		assert.Assert(t, ok, "no %s", key)
	}
	assert.Assert(t, len(out.Resources) > 0)
	assert.Assert(t, len(out.Relations) > 0)
	assert.Assert(t, len(out.LoweredFiles) > 0)
	assert.Assert(t, len(out.Lowered.Produced) > 0)
	assert.Assert(t, len(out.Lowered.Resources) > 0)
}

func TestCompileCutsViews(t *testing.T) {
	// The fixture names two regions, so the build with none refuses to cut it.
	views := compile(t, result.NoRegions{}).Views
	assert.DeepEqual(t, views.Destinations, []string{schema.DefaultRegion})
	assert.DeepEqual(t, views.Named, []string{"region-1", "region-2"})
	assert.Assert(t, views.Refused != "")
	assert.Assert(t, views.Views == nil)

	views = compile(t, result.Named{}).Views
	assert.DeepEqual(t, views.Destinations, []string{"region-1", "region-2"})
	assert.Equal(t, len(views.Views), 2)
	assert.Assert(t, len(views.Views["region-1"].Roles) > 0)

	views = compile(t, result.Listed{"region-2"}).Views
	assert.DeepEqual(t, views.Destinations, []string{"region-2"})
}

func TestViewsInAnEnvironment(t *testing.T) {
	out := compile(t, result.NoRegions{})
	flat := map[string]any{"object": out.Object, "indexes": out.Indexes}
	views := result.Views(flat, "prod", schema.Preview("region-1"))
	assert.DeepEqual(t, views.Destinations, []string{"region-1"})
}

// projects is every project the repository keeps: the fixtures and the dream corpus,
// the refused ones too.
func projects(t *testing.T) []string {
	var out []string
	for _, root := range []string{"../../fixtures", "../../../../../../instance/dream/projects"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() && d.Name() == "project.yaml" {
				out = append(out, filepath.Dir(path))
			}
			return err
		})
		assert.NilError(t, err)
	}
	assert.Assert(t, len(out) > 20)
	return out
}

func compiler(t *testing.T, dir string, opts ...schema.Option) *schema.Compiler {
	c, err := schema.New(append([]schema.Option{schema.WithLocal(dir), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject)}, opts...)...)
	assert.NilError(t, err)
	return c
}

// One read, with its second pass reusing the first, answers what a compile reading
// every document in each pass does, over every project there is.
func TestAuthoredAndCompiledOverEveryProject(t *testing.T) {
	for _, dir := range projects(t) {
		t.Run(dir, func(t *testing.T) {
			ctx := context.Background()
			authored, compiled, validations, err := compiler(t, dir).AuthoredAndCompiled(ctx)
			compiledAlone, compiledValidations, aloneErr := compiler(t, dir).Compile(ctx)

			separate := compiler(t, dir, interp.WithSeparatePasses())
			wantAuthored, wantValidations, wantErr := separate.Authored(ctx)
			var wantCompiled schema.Object
			var wantCompiledValidations []schema.NextValidation
			if wantErr == nil {
				wantCompiled, wantCompiledValidations, wantErr = compiler(t, dir, interp.WithSeparatePasses()).Compile(ctx)
			}
			if wantErr != nil {
				assert.Error(t, err, wantErr.Error())
				assert.Error(t, aloneErr, wantErr.Error())
				return
			}
			assert.NilError(t, err)
			assert.NilError(t, aloneErr)
			assert.DeepEqual(t, authored.Flat(), wantAuthored.Flat())
			assert.DeepEqual(t, compiled.Flat(), wantCompiled.Flat())
			assert.DeepEqual(t, compiledAlone.Flat(), wantCompiled.Flat())
			assert.DeepEqual(t, validations, wantValidations)
			assert.DeepEqual(t, compiledValidations, wantCompiledValidations)
		})
	}
}

// The validations of one project come in one order, however often it compiles.
func TestValidationsComeInOneOrder(t *testing.T) {
	for _, dir := range projects(t) {
		t.Run(dir, func(t *testing.T) {
			_, first, err := compiler(t, dir).Compile(context.Background())
			if err != nil {
				return
			}
			for range 4 {
				_, again, err := compiler(t, dir).Compile(context.Background())
				assert.NilError(t, err)
				assert.DeepEqual(t, again, first)
			}
		})
	}
}

// The views of the build with no regions read the audit the compile ran, and say what
// running it again would.
func TestTheViewsShareTheCompilesAudit(t *testing.T) {
	c, err := schema.New(schema.WithVirtual(memFs(t, files(t)), "/"), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
	assert.NilError(t, err)
	lowered, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	want := result.Views(lowered.Flat(), "", schema.WithNoRegions())
	got := compile(t, result.NoRegions{}).Views

	assert.DeepEqual(t, got.Destinations, want.Destinations)
	assert.DeepEqual(t, got.Named, want.Named)
	assert.DeepEqual(t, got.Views, want.Views)
	assert.DeepEqual(t, unordered(got.Notes), unordered(want.Notes))
	assert.Equal(t, got.Refused != "", want.Refused != "")
}

// unordered is notes in an order of their own: an audit lists them in map order.
func unordered(notes []result.Finding) []string {
	var out []string
	for _, n := range notes {
		out = append(out, fmt.Sprint(n))
	}
	sort.Strings(out)
	return out
}

func TestCompileRefusesBrokenConfig(t *testing.T) {
	in := files(t)
	in["project.yaml"] = "name: [unclosed"
	_, err := result.Compile(memFs(t, in), "main", schema.UnissuedProject, result.NoRegions{})
	var at *engine.LocatedError
	assert.Assert(t, errors.As(err, &at), "%v", err)
	assert.Equal(t, at.File, "/project.yaml")
}

// The page compiles with no session, and a reference naming nothing is still placed.
func TestAReferenceNamingNothingIsPlaced(t *testing.T) {
	in := files(t)
	in["function/checkout.yaml"] = strings.Replace(in["function/checkout.yaml"], "package: paylib\n", "package: nothing-here\n", 1)
	_, err := result.Compile(memFs(t, in), "main", schema.UnissuedProject, result.NoRegions{})
	var at *engine.LocatedError
	assert.Assert(t, errors.As(err, &at), "%v", err)
	assert.Equal(t, at.File, "/function/checkout.yaml")
	assert.DeepEqual(t, at.Field, []string{"package"})
}

// A project refused for more than one reason is refused for the same one every time.
func TestTheRefusalNamesOneReason(t *testing.T) {
	first := compile(t, result.NoRegions{}).Views.Refused
	assert.Assert(t, first != "")
	for range 8 {
		assert.Equal(t, compile(t, result.NoRegions{}).Views.Refused, first)
	}
}
