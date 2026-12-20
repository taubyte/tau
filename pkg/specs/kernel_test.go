package specs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/fsys"
	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// kernel_test covers the generated Check from outside: the arms are covered by the
// generated tests beside it; these are the entry points and what spans resources.

func coherent() *pb.Compiled {
	return &pb.Compiled{Object: &pb.Root{
		Id:           "root",
		Name:         "shop",
		Environments: map[string]*pb.RootEnvironmentsEntry{"prod": {Branches: []string{"main"}}},
		Package: map[string]*pb.Package{
			"p1": {Name: "api", Type: "wasm"},
		},
		Function: map[string]*pb.Function{
			"f1": {Name: "get", Package: "p1", Implements: "handler", Execution: &pb.FunctionExecution{Memory: 1, Timeout: 1}},
		},
	}}
}

func TestACoherentObjectBreaksNothing(t *testing.T) {
	require.Empty(t, specs.Check(coherent()))
	require.NoError(t, specs.Checked(coherent()))
	require.Empty(t, specs.Check(&pb.Compiled{}), "no object is Of's to refuse")

	p, err := specs.Of(coherent())
	require.NoError(t, err)
	require.Equal(t, "root", p.ID())
}

func TestAReferenceNamesAResourceOfItsKindHere(t *testing.T) {
	doc := coherent()
	doc.Object.Function["f1"].Package = "ghost"
	got := specs.Check(doc)
	require.Equal(t, []specs.Violation{{Rule: specs.RuleReference, At: "function/f1/package", Detail: `"ghost" names nothing in this object`}}, got)

	doc.Object.Function["f1"].Package = "f1"
	got = specs.Check(doc)
	require.Equal(t, `reference: function/f1/package: "f1" is a function, not a package`, got[0].String())
}

func TestAnIDHeldTwiceIsRefused(t *testing.T) {
	doc := coherent()
	doc.Object.Package["f1"] = &pb.Package{Name: "twin", Type: "wasm"}
	got := specs.Check(doc)
	require.Len(t, got, 1)
	require.Equal(t, specs.RuleIdentity, got[0].Rule)
	// the same report whichever holder the walk met first
	require.Equal(t, "f1", got[0].At)
	require.Equal(t, "is held 2 times, as a function, a package", got[0].Detail)
}

func TestAResourceFiledUnderNoIDIsRefused(t *testing.T) {
	doc := coherent()
	doc.Object.Package[""] = &pb.Package{Name: "api", Type: "wasm"}
	got := specs.Check(doc)
	require.Len(t, got, 1)
	require.Equal(t, "package/", got[0].At)
	require.Equal(t, "is filed under no id", got[0].Detail)
}

// `source: services/api` is the bare path, which takes no branch; a branch's own field
// written with no branch taken is a source the compile could not have produced.
func TestASourceTakesABranchOnlyWhenItWritesOne(t *testing.T) {
	doc := coherent()
	doc.Object.Package["p1"].Source = &pb.PackageSource{Value: "services/api"}
	require.Empty(t, specs.Check(doc))

	doc.Object.Package["p1"].Source = &pb.PackageSource{Git: "https://gitlab.com/acme/api"}
	require.Equal(t, []specs.Violation{{Rule: specs.RulePresent, At: "package/p1/source/kind", Detail: "is required"}}, specs.Check(doc))

	doc.Object.Package["p1"].Source.Kind = "git"
	require.Empty(t, specs.Check(doc))
}

func TestAnIncoherentObjectIsAnError(t *testing.T) {
	doc := coherent()
	doc.Object.Function["f1"].Package = ""
	doc.Object.Function["f1"].Implements = "nonsense"

	err := specs.Checked(doc)
	require.True(t, errors.Is(err, specs.ErrIncoherent))
	var inc *specs.IncoherentError
	require.True(t, errors.As(err, &inc))
	require.Len(t, inc.Violations, 2)
	require.Equal(t, 2, strings.Count(err.Error(), "\n  "), err.Error())

	_, err = specs.Of(doc)
	require.ErrorIs(t, err, specs.ErrIncoherent, "a node never runs it")
}

// Every deployment every corpus project declares, compiled as plm compiles it: the
// kernel accepts each, and none is skipped.
func TestTheKernelAcceptsEveryCorpusObject(t *testing.T) {
	compiled := 0
	require.NoError(t, filepath.WalkDir("../../instance/dream/projects/with", func(path string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "project.yaml" {
			return err
		}
		dir := filepath.Dir(path)
		envs, err := schema.EnvironmentsOf(fsys.Dir(dir), "/")
		require.NoError(t, err)
		names := schema.EnvironmentNames(envs)
		for _, env := range names {
			c, err := schema.New(schema.WithLocal(dir), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject),
				schema.WithEnvironments(names...), schema.WithEnvironment(env))
			require.NoError(t, err)
			obj, _, err := c.Compile(context.Background())
			require.NoError(t, err, "%s in %s", path, env)
			msg, err := specs.Map(obj)
			require.NoError(t, err)
			require.Empty(t, specs.Check(msg), "%s in %s", path, env)
			compiled++
		}
		return nil
	}))
	require.NotZero(t, compiled)
}
