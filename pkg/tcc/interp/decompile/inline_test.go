package decompile

import (
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"gotest.tools/v3/assert"
)

func TestWriteInlined(t *testing.T) {
	// no filesystem to write to, nothing to do
	assert.NilError(t, (&Decompiler{}).writeInlined(map[string][]string{"a": {"x"}}))

	fs := fsys.NewMem()
	d := &Decompiler{files: fsys.Sub(fs, "/out")}
	assert.NilError(t, d.writeInlined(map[string][]string{
		"dns/example.com.zone": {"; head", "", "@ IN MX 10 mail."},
		"empty.zone":           {},
	}))
	body, err := fs.ReadFile("/out/dns/example.com.zone")
	assert.NilError(t, err)
	assert.Equal(t, string(body), "; head\n\n@ IN MX 10 mail.\n")
	body, err = fs.ReadFile("/out/empty.zone")
	assert.NilError(t, err)
	assert.Equal(t, string(body), "")

	// rooted: a path in an object from outside cannot write beside the tree
	assert.Assert(t, d.writeInlined(map[string][]string{"../escape": {"x"}}) != nil)

	ro := &Decompiler{files: fsys.ReadOnly(fsys.NewMem())}
	assert.ErrorContains(t, ro.writeInlined(map[string][]string{"dns/z": {"x"}}), "writing dns/z")
}
