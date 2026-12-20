package specs_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
)

// What a real compile cannot produce: a truncated object, an index entry pointing at
// nothing. A reader must not panic on them.

// published is a compiled object as the bytes manifests holds, read back.
func published(t *testing.T, doc *pb.Compiled) (*specs.Project, error) {
	t.Helper()
	// a compiled object always declares a deployment: the compile refuses one with none
	if root := doc.GetObject(); root != nil && len(root.Environments) == 0 {
		root.Environments = map[string]*pb.RootEnvironmentsEntry{"prod": {Branches: []string{"main"}}}
	}
	b, err := specs.Encode(doc)
	require.NoError(t, err)
	return specs.Load(b)
}

func indexed(root *pb.Root, index map[string][]string) *pb.Compiled {
	doc := &pb.Compiled{Object: root, Indexes: map[string]*pb.Strings{}}
	for k, links := range index {
		doc.Indexes[k] = &pb.Strings{Values: links}
	}
	return doc
}

func TestBytesThatAreNotACompiledProject(t *testing.T) {
	_, err := specs.Load([]byte{0xff})
	require.Error(t, err)

	_, err = published(t, &pb.Compiled{Indexes: map[string]*pb.Strings{}})
	require.ErrorIs(t, err, specs.ErrNoObject)

	_, err = published(t, &pb.Compiled{Object: &pb.Root{Name: "shop"}})
	require.ErrorIs(t, err, specs.ErrNoID, "an object with no id cannot be indexed under one")

	// An object with no index at all loads: it is a project with nothing in it,
	// which is different from a broken one.
	p, err := published(t, &pb.Compiled{Object: &pb.Root{Id: "p1", Name: "shop"}})
	require.NoError(t, err)
	require.Equal(t, "p1", p.ID())
	require.Equal(t, "shop", p.Name())

	_, _, err = p.Resource(nil, "function", "anything")
	require.ErrorIs(t, err, specs.ErrNotFound)
}

func TestAnIndexEntryThatNamesNothing(t *testing.T) {
	type testCase struct {
		name   string
		target string
	}
	for _, c := range []testCase{
		{"not a path at all", "nonsense"},
		{"the wrong prefix", "a/b/c/d/e"},
		{"a path into an empty object", "branches/main/projects/p1/function/rid"},
		{"a path that stops at a kind", "branches/main/projects/p1/function"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, err := published(t, indexed(&pb.Root{Id: "p1"}, map[string][]string{"projects/p1/function/f/links": {c.target}}))
			require.NoError(t, err)
			_, _, err = p.Resource(nil, "function", "f")
			require.ErrorIs(t, err, specs.ErrBadIndex)
		})
	}
}

func TestAMalformedNamespaceLink(t *testing.T) {
	p, err := published(t, indexed(&pb.Root{Id: "p1"}, map[string][]string{"projects/p1/namespace/shop/links": {""}}))
	require.NoError(t, err)
	_, _, err = p.Resource([]string{"shop"}, "function", "f")
	require.ErrorIs(t, err, specs.ErrBadIndex)
}

func TestAnIndexEntryWithNoLinks(t *testing.T) {
	p, err := published(t, indexed(&pb.Root{Id: "p1"}, map[string][]string{
		"projects/p1/function/f/links": {},
		"projects/p1/function/h":       {"branches/main/projects/p1/function/rid"},
	}))
	require.NoError(t, err)
	names, err := p.Names(nil, "function")
	require.NoError(t, err)
	require.Empty(t, names, "an entry with nothing usable in it is not a resource")
}

func TestTheLastLinkIsTheCurrentOne(t *testing.T) {
	p, err := published(t, indexed(&pb.Root{Id: "p1", Package: map[string]*pb.Package{
		"old": {Name: "f", Type: "oci", Source: &pb.PackageSource{Kind: "image", Image: "v1"}},
		"new": {Name: "f", Type: "oci", Source: &pb.PackageSource{Kind: "image", Image: "v2"}},
	}}, map[string][]string{"projects/p1/package/f/links": {
		"branches/main/projects/p1/package/old",
		"branches/main/projects/p1/package/new",
	}}))
	require.NoError(t, err)
	r, id, err := p.Resource(nil, "package", "f")
	require.NoError(t, err)
	require.Equal(t, "new", id)
	require.Equal(t, "v2", specs.ReadPackage(r).Source.Image)
}

func TestABranchWithASlashInItStaysOneSegment(t *testing.T) {
	p, err := published(t, indexed(&pb.Root{Id: "p1",
		Package: map[string]*pb.Package{"pid": {Name: "f", Type: "wasm"}},
		Function: map[string]*pb.Function{"rid": {Name: "f", Package: "pid", Implements: "handler",
			Execution: &pb.FunctionExecution{Memory: 1, Timeout: 1}}}},
		map[string][]string{"projects/p1/function/f/links": {"branches/release%2F1.2/projects/p1/function/rid"}}))
	require.NoError(t, err)
	_, id, err := p.Resource(nil, "function", "f")
	require.NoError(t, err)
	require.Equal(t, "rid", id)
}

func TestTheZeroResourceIsNone(t *testing.T) {
	var r specs.Resource
	require.False(t, r.Exists())
	require.Nil(t, r.Reaches("cache"))
	require.Equal(t, specs.Source{}, r.Source())
	require.Nil(t, r.Variables())
}
