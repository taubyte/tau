package schema

import (
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"gotest.tools/v3/assert"
)

func TestKindFromReadsTheSwitchOrThePath(t *testing.T) {
	root := []*engine.Node{
		engine.DefineGroup("doors", engine.DefineIter([]*engine.Attribute{
			engine.String("kind", engine.Path("to", engine.Either("room", "hall")), engine.Captures()),
			engine.String("plain", engine.Path("about", "kind")),
		})),
	}

	kind, at := kindFrom(root, "doors", "kind", []string{"to", "hall", "name"})
	assert.Equal(t, kind, "hall")
	assert.Assert(t, at == nil)

	kind, at = kindFrom(root, "doors", "plain", []string{"to", "name"})
	assert.Equal(t, kind, "")
	assert.DeepEqual(t, at, []string{"about", "kind"})

	kind, at = kindFrom(root, "doors", "ghost", []string{"x"})
	assert.Equal(t, kind, "")
	assert.Assert(t, at == nil)
}
