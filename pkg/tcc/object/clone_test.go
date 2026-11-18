package object

import (
	"testing"

	"gotest.tools/v3/assert"
)

func TestACloneSharesNothing(t *testing.T) {
	o := New[Refrence]()
	o.Set("name", "orders")
	o.Set("tags", []string{"a", "b"})
	o.Set("steps", []any{map[string]any{"name": "one", "with": []any{"x"}}})
	o.Set("none", []any(nil))
	o.Set("nothing", nil)
	o.Set("empty", map[string]any(nil))
	child, err := o.CreatePath("access", "kv")
	assert.NilError(t, err)
	child.Set("ops", []string{"get"})

	c := o.Clone()
	assert.DeepEqual(t, c.Flat(), o.Flat())
	assert.Assert(t, c.Get("none").([]any) == nil)
	assert.Assert(t, c.Get("empty").(map[string]any) == nil)

	c.Get("tags").([]string)[0] = "changed"
	c.Get("steps").([]any)[0].(map[string]any)["with"].([]any)[0] = "changed"
	cc, err := c.Fetch("access", "kv")
	assert.NilError(t, err)
	cc.Set("ops", []string{"put"})
	assert.DeepEqual(t, o.Get("tags"), Refrence([]string{"a", "b"}))
	assert.DeepEqual(t, o.Get("steps"), Refrence([]any{map[string]any{"name": "one", "with": []any{"x"}}}))
	assert.DeepEqual(t, child.Get("ops"), Refrence([]string{"get"}))

	opaque := New[Opaque]()
	opaque.Set("body", Opaque("abc"))
	copied := opaque.Clone()
	copied.Get("body")[0] = 'z'
	assert.Equal(t, string(opaque.Get("body")), "abc")
}
