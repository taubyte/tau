package interp

import (
	"strconv"
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"gotest.tools/v3/assert"
)

// handed answers with every instance it was handed, under its tag.
type handed struct{ tag string }

func (h handed) Check(_ *Checked, held []Instance) []string {
	out := make([]string, 0, len(held))
	for _, in := range held {
		out = append(out, h.tag+" "+in.Scope+"|"+in.Kind+"/"+in.Name)
	}
	return out
}

// reachedBy answers, for each instance it holds, how many references the compile
// resolved to it.
type reachedBy struct{}

func (reachedBy) Check(c *Checked, held []Instance) []string {
	var out []string
	for _, in := range held {
		n := 0
		for _, e := range c.Edges {
			if e.To == in.ID {
				n++
			}
		}
		out = append(out, in.Name+"<-"+strconv.Itoa(n))
	}
	return out
}

func TestChecksRunOnWhatTheyAreDeclaredOn(t *testing.T) {
	v := edgeVocab()
	flat, _, err := covCompile(t, v, edgeProject)
	assert.NilError(t, err)

	root := v.root()
	db := engine.KindOf(root.Children, "db")
	Checks[*Checked, string](handed{"db"})(db)
	Checks[*Checked, string](reachedBy{})(db)
	Checks[*Checked, string](handed{"root"})(root)

	c := NewChecked(root, flat)
	assert.DeepEqual(t, RunChecks[*Checked, string](root, c, c), []string{
		"db |db/orders", "db shop|db/local",
		"orders<-8", "local<-5",
		"root |db/orders", "root |fn/a", "root shop|db/local", "root shop|fn/b", "root shop/eu|fn/c",
	})

	assert.Equal(t, len(RunChecks[*Checked, string](v.root(), c, c)), 0, "a root declaring nothing runs nothing")
}

// findCase is a path written in a scope, and the id it names, "" for none.
type findCase struct{ own, path, id string }

func TestCheckedReadsACompiledObjectOnce(t *testing.T) {
	v := edgeVocab()
	flat, _, err := covCompile(t, v, edgeProject)
	assert.NilError(t, err)
	c := NewChecked(v.root(), flat)

	assert.Equal(t, len(c.Of("space")), 3)
	assert.Equal(t, len(c.Of("nothing")), 0)
	assert.Equal(t, len(c.Resources()), 5, "scopes are instances, not resources")
	assert.Equal(t, len(c.Edges), len(ResolvedOf(flat).Edges))
	assert.Equal(t, c.Lowered.Produced("f1"), false)

	in, ok := c.ByID("f2")
	assert.Assert(t, ok)
	assert.Equal(t, in.Scope+"|"+in.Name, "shop|b")
	_, ok = c.ByID("ghost")
	assert.Assert(t, !ok)

	for _, tc := range []findCase{
		{"shop", "local", "d2"},
		{"shop/eu", "/orders", "d1"},
		{"", "shop/local", "d2"},
		{"shop/eu", "local", ""},
	} {
		in, ok := c.Find("db", tc.own, tc.path)
		assert.Equal(t, ok, tc.id != "", "%s from %q", tc.path, tc.own)
		assert.Equal(t, in.ID, tc.id)
	}
}
