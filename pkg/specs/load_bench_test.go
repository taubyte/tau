package specs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// BenchmarkLoad is what a node pays to read a project the first time: the bytes
// manifests holds, to the project it runs.
func BenchmarkLoad(b *testing.B) {
	c, err := schema.New(schema.WithLocal(basicFixture), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(b, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(b, err)
	msg, err := specs.Map(obj)
	require.NoError(b, err)
	compiled, err := specs.Encode(msg)
	require.NoError(b, err)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := specs.Load(compiled); err != nil {
			b.Fatal(err)
		}
	}
}
