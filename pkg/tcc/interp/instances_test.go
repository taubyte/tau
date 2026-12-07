package interp

import (
	"testing"

	"gotest.tools/v3/assert"
)

func TestInstancesAreEveryResourceAndScope(t *testing.T) {
	for _, v := range []covVocab{{}, {fnIndex: noIndex{}}} {
		flat, _, err := covCompile(t, v, covProject)
		assert.NilError(t, err)

		var got []string
		for _, in := range Instances(v.root(), flat) {
			what := "-"
			if in.Resource {
				what = "r"
			}
			if in.Container {
				what += "c"
			}
			got = append(got, in.Scope+"|"+in.Kind+"/"+in.Name+"|"+in.ID+"|"+what)
		}
		assert.DeepEqual(t, got, []string{
			"|db/orders|d1|r", "|fn/a|f1|r", "|space/empty|s3|-c", "|space/shop|s1|-c",
			"shop|db/local|d2|r", "shop|fn/b|f2|r", "shop|space/eu|s2|-c",
			"shop/eu|fn/c|f3|r",
		})
	}
	assert.Equal(t, len(Instances(nil, map[string]any{"db": map[string]any{"d1": map[string]any{"name": "x"}}})), 0)
}
