package schema_test

import (
	"strings"
	"testing"

	engine "github.com/taubyte/tau/pkg/tcc/engine"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

func TestAKeyIsSegmentsNeverASlashedString(t *testing.T) {
	engine.EachNode(schema.CompileRoot(), func(g *engine.Node) bool {
		for _, a := range g.Attributes {
			for _, seg := range a.Segments {
				assert.Assert(t, !strings.Contains(seg, "/"),
					"%v: key segment %q of %q carries a slash", g.Match, seg, a.Name)
			}
			if len(a.Segments) == 0 {
				assert.Assert(t, !strings.Contains(a.Name, "/"),
					"%v: attribute %q carries a slash but declares no segments", g.Match, a.Name)
				continue
			}
			assert.Equal(t, a.Name, strings.Join(a.Segments, "/"),
				"%v: identity must be the key, joined", g.Match)
		}
		return true
	})
}
