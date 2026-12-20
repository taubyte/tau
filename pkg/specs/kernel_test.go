package specs_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// kernel_test covers the generated Check from outside: the arms are covered by the
// generated tests beside it; these are the entry points and what spans resources.

func coherent() *pb.Compiled {
	return &pb.Compiled{Object: &pb.Root{
		Id:   "root",
		Name: "shop",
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
	require.Contains(t, got[0].Detail, "is also a")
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

// largestCorpusObject is the biggest compiled object of the corpus's projects, every
// one of which the kernel must accept.
func largestCorpusObject(tb testing.TB) *pb.Compiled {
	tb.Helper()
	var largest *pb.Compiled
	root := "../../instance/dream/projects/with"
	require.NoError(tb, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "project.yaml" {
			return err
		}
		c, err := schema.New(schema.WithLocal(filepath.Dir(path)), schema.WithBranch("main"), schema.WithProject(schema.UnissuedProject))
		require.NoError(tb, err)
		obj, _, err := c.Compile(context.Background())
		if err != nil {
			// a project with environments compiles per environment; plm's tests run those
			return nil
		}
		msg, err := specs.Map(obj)
		require.NoError(tb, err)
		require.Empty(tb, specs.Check(msg), path)
		if largest == nil || proto.Size(msg) > proto.Size(largest) {
			largest = msg
		}
		return nil
	}))
	require.NotNil(tb, largest)
	return largest
}

func TestTheKernelAcceptsEveryCorpusObject(t *testing.T) {
	largestCorpusObject(t)
}

func BenchmarkCheckTheLargestCorpusObject(b *testing.B) {
	doc := largestCorpusObject(b)
	b.ReportAllocs()
	for b.Loop() {
		specs.Check(doc)
	}
}
