package specs_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// basicCompiled is the basic fixture compiled, as the message a deploy publishes.
func basicCompiled(b *testing.B) *pb.Compiled {
	c, err := schema.New(schema.WithLocal(basicFixture), schema.WithBranch("main"), schema.WithProject("shop"))
	require.NoError(b, err)
	obj, _, err := c.Compile(context.Background())
	require.NoError(b, err)
	msg, err := specs.Map(obj)
	require.NoError(b, err)
	return msg
}

// BenchmarkLoad is what a node pays to read a project the first time: the bytes
// manifests holds, to the project it runs.
func BenchmarkLoad(b *testing.B) {
	compiled, err := specs.Encode(basicCompiled(b))
	require.NoError(b, err)

	b.ReportAllocs()
	for b.Loop() {
		if _, err := specs.Load(compiled); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCheck is the part of Load that rechecks the object, on the same object.
func BenchmarkCheck(b *testing.B) {
	msg := basicCompiled(b)

	b.ReportAllocs()
	for b.Loop() {
		specs.Check(msg)
	}
}
