package gen

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/engine"
)

func blockKinds() []*engine.Node {
	return []*engine.Node{
		engine.DefineGroup("pkg", engine.DefineIter([]*engine.Attribute{
			engine.String("id", engine.Required()),
			engine.String("type"),
		},
			engine.Resource("pkg", "Pkg", "Pkg", "pkg"),
			engine.Nested(engine.DefineBlock("build", []*engine.Attribute{
				engine.String(engine.Key("dockerfile", "path")),
			},
				engine.DefineList("steps", []*engine.Attribute{
					engine.String("name", engine.Required()),
					engine.StringSlice("commands"),
				}),
				engine.DefineGroup("inputs", engine.DefineIter([]*engine.Attribute{engine.String("name")})),
			)),
		)),
	}
}

// A block's fields are read one key down, and its groups at their whole path, as
// members of the block's own type.
func TestABlockIsReadAtItsKey(t *testing.T) {
	root := blockKinds()
	var paths []string
	for _, l := range Locations(root, "pkg") {
		paths = append(paths, l.Path())
	}
	require.Contains(t, paths, "build/dockerfile/path")

	var groups []string
	for _, g := range Groups(root, "pkg") {
		groups = append(groups, g.Path())
	}
	require.Equal(t, []string{"build/inputs", "build/steps"}, groups)

	b, err := RenderReaders("specs", root, []string{"pkg"}, engine.Root(nil, root...).With(engine.Identity("id", "name")))
	require.NoError(t, err)
	out := string(b)
	require.Contains(t, out, `out.DockerfilePath = m.GetDockerfilePath()`, "a block's field is its message's")
	require.Contains(t, out, "for _, e := range m.GetSteps() {")
	require.Contains(t, out, "for k, e := range es {")
	require.Contains(t, out, `out.Build = fromPkgBuild(m.GetBuild())`)
	require.Contains(t, out, `len(m.GetSteps()) > 0`, "a block of groups alone is still declared when written")
}

// A field declared twice at one place is one field.
func TestAFieldDeclaredTwiceIsLocatedOnce(t *testing.T) {
	kind := engine.DefineIter([]*engine.Attribute{engine.String("type"), engine.String("type")})
	fields, groups := shapeOf(kind, named{})
	require.Len(t, fields, 1)
	require.Empty(t, groups)
}

// A block's field is addressed through the block, its key split where it declares no
// path of its own.
func TestABlocksFieldsAreAddressedThroughIt(t *testing.T) {
	kind := engine.DefineIter([]*engine.Attribute{engine.String("type")},
		engine.Nested(engine.DefineBlock("build", []*engine.Attribute{{Name: "dockerfile/path"}},
			engine.DefineList("steps", []*engine.Attribute{engine.String("name")}),
		)),
	)
	attrs := withBlocks(kind)
	require.Len(t, attrs, 2)
	require.Equal(t, "build/dockerfile/path", attrs[1].Name)
	require.Equal(t, []engine.StringMatch{"build", "dockerfile", "path"}, attrs[1].Path)
	require.Equal(t, []string{"build", "dockerfile/path"}, attrs[1].Segments)
}
