package interp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/object"
	"gotest.tools/v3/assert"
)

// covVocab is a small vocabulary with every cross-resource feature: a db kind, a fn kind
// that references dbs, and a `space` scope that holds both and spaces of its own. fnIndex and dbIndex are the index footprints.
type covVocab struct {
	fnIndex, dbIndex Indexer
	fnAttrs          []*engine.Attribute
	fnExtra          []any
}

func covIdentity(attrs ...*engine.Attribute) []*engine.Attribute {
	return append([]*engine.Attribute{engine.String("id", engine.Required(), engine.Generated(engine.GenUUID)), engine.String("name")}, attrs...)
}

func (v covVocab) resources() []*engine.Node {
	db := engine.DefineIter(covIdentity(), engine.Resource("db", "Db", "Db", "db"))
	if v.dbIndex != nil {
		Indexes(1, v.dbIndex)(db)
	}
	fnAttrs := covIdentity(
		engine.String("store", engine.Ref("db")),
		engine.StringSlice("reads", engine.Ref("db")),
		engine.StringSlice("labels"),
		engine.String("host", engine.EmitValidation("dns", "hostCheck")),
	)
	fn := engine.DefineIter(append(fnAttrs, v.fnAttrs...), append([]any{engine.Resource("fn", "Fn", "Fn", "fn")}, v.fnExtra...)...)
	if v.fnIndex != nil {
		Indexes(0, v.fnIndex)(fn)
	}
	return []*engine.Node{
		engine.DefineGroup("db", db),
		engine.DefineGroup("fn", fn),
	}
}

func (v covVocab) space(depth int) *engine.Node {
	children := v.resources()
	if depth > 1 {
		children = append(children, v.space(depth-1))
	}
	return engine.DefineGroup("space", engine.DefineIterGroup(covIdentity(), children...).With(engine.Leaf("meta")))
}

func (v covVocab) root() *engine.Node {
	return engine.Root([]*engine.Attribute{engine.String("id")}, append(v.resources(), v.space(2))...).
		With(engine.Leaf("project"), engine.Identity("id", "name"))
}

// covProject is one project: dbs and fns at the root, in a space, and in a space inside it.
var covProject = map[string]string{
	"/project.yaml":                  "id: root\n",
	"/db/orders.yaml":                "id: d1\n",
	"/fn/a.yaml":                     "id: f1\nstore: orders\nreads: [orders]\nlabels: ['tag:hot', 'x']\nhost: a.com\n",
	"/space/shop/meta.yaml":          "id: s1\n",
	"/space/shop/db/local.yaml":      "id: d2\n",
	"/space/shop/fn/b.yaml":          "id: f2\nstore: local\nreads: [local]\nhost: b.com\n",
	"/space/shop/space/eu/meta.yaml": "id: s2\n",
	"/space/shop/space/eu/fn/c.yaml": "id: f3\nreads: [/shop/local]\n",
	"/space/empty/meta.yaml":         "id: s3\n",
}

func covCompile(t *testing.T, v covVocab, files map[string]string, opts ...Option) (map[string]any, []NextValidation, error) {
	t.Helper()
	root := v.root()
	fs := afero.NewMemMapFs()
	for p, s := range files {
		assert.NilError(t, afero.WriteFile(fs, p, []byte(s), 0o644))
	}
	c, err := New(engine.SchemaDefinition(root), root, append([]Option{WithVirtual(fs, "/")}, opts...)...)
	assert.NilError(t, err)
	obj, vals, err := c.Compile(context.Background())
	if err != nil {
		return nil, vals, err
	}
	return obj.Flat(), vals, nil
}

func covWith(files map[string]string, extra map[string]string) map[string]string {
	out := map[string]string{}
	for k, s := range files {
		out[k] = s
	}
	for k, s := range extra {
		out[k] = s
	}
	return out
}

func scopeKey(ic IndexCtx) string {
	parts := make([]string, 0, len(ic.Scope))
	for _, l := range ic.Scope {
		parts = append(parts, l.Kind+":"+l.ID)
	}
	return strings.Join(parts, ",")
}

func TestIndexDriverWritesWhatTheVocabularyReturns(t *testing.T) {
	v := covVocab{
		fnIndex: func(ic IndexCtx) ([]IndexEntry, error) {
			return []IndexEntry{
				Link("by-name/"+ic.Scope.IDs()+"/"+ic.Name, ic.ID),
				Link("by-name/"+ic.Scope.IDs()+"/"+ic.Name, ic.ID),
				Link("all", ic.Kind+"/"+ic.ID),
				Set("who/"+ic.ID, ic.Project+"|"+ic.Branch+"|"+scopeKey(ic)),
			}, nil
		},
		dbIndex: func(ic IndexCtx) ([]IndexEntry, error) {
			return []IndexEntry{Link("all", ic.Kind+"/"+ic.ID)}, nil
		},
	}
	files := covWith(covProject, map[string]string{"/space/shop/space/eu/fn/c.yaml": "id: f3\nreads: [/shop/local]\nhost: c.com\n"})
	flat, vals, err := covCompile(t, v, files, WithBranch("main"))
	assert.NilError(t, err)

	idx := flat[IndexesKey].(map[string]any)
	assert.DeepEqual(t, idx["by-name//a"], []string{"f1"})
	assert.DeepEqual(t, idx["by-name/s1/b"], []string{"f2"})
	assert.DeepEqual(t, idx["by-name/s1/s2/c"], []string{"f3"})

	assert.Equal(t, idx["who/f1"], "root|main|")
	assert.Equal(t, idx["who/f2"], "root|main|space:s1")
	assert.Equal(t, idx["who/f3"], "root|main|space:s1,space:s2")

	// fn at position 0 is indexed, in every scope, before db at position 1
	all := idx["all"].([]string)
	assert.Equal(t, all[0], "fn/f1")
	assert.Equal(t, all[len(all)-1], "db/d2")
	assert.Equal(t, strings.Join(all, " "), "fn/f1 fn/f2 fn/f3 db/d1 db/d2")

	// The project under the identity field the schema names, and the whole scope chain.
	assert.DeepEqual(t, vals, []NextValidation{
		engine.NewNextValidation("dns", "a.com", "hostCheck", map[string]any{"id": "root"}),
		engine.NewNextValidation("dns", "b.com", "hostCheck", map[string]any{"id": "root", ValidationScope: ScopeChain{{Kind: "space", ID: "s1"}}}),
		engine.NewNextValidation("dns", "c.com", "hostCheck", map[string]any{"id": "root", ValidationScope: ScopeChain{{Kind: "space", ID: "s1"}, {Kind: "space", ID: "s2"}}}),
	})

	_, ok := flat[ProjectKey].(map[string]any)
	assert.Assert(t, ok, "an indexed compile is chrooted under %q", ProjectKey)
}

func TestIndexDriverReportsAnIndexerError(t *testing.T) {
	v := covVocab{fnIndex: func(ic IndexCtx) ([]IndexEntry, error) {
		if ic.ID == "f2" {
			return nil, errors.New("boom")
		}
		return nil, nil
	}}
	_, _, err := covCompile(t, v, covProject)
	assert.ErrorContains(t, err, "indexing fn f2 failed with boom")
}

func TestScopeChainIDs(t *testing.T) {
	assert.Equal(t, ScopeChain(nil).IDs(), "")
	assert.Equal(t, ScopeChain{{Kind: "space", ID: "a"}, {Kind: "made", ID: "b"}}.IDs(), "a/b")
}

func TestIndexEntryConstructors(t *testing.T) {
	assert.DeepEqual(t, Link("p", 1), IndexEntry{Path: "p", Value: 1, Append: true})
	assert.DeepEqual(t, Set("p", "v"), IndexEntry{Path: "p", Value: "v"})
}

func TestIndexAllStopsAtTheFirstError(t *testing.T) {
	calls := 0
	ok := func(IndexCtx) ([]IndexEntry, error) { calls++; return []IndexEntry{Set("a", 1)}, nil }
	bad := func(IndexCtx) ([]IndexEntry, error) { calls++; return nil, errors.New("no") }
	out, err := indexAll(ok, ok)(IndexCtx{})
	assert.NilError(t, err)
	assert.Equal(t, len(out), 2)
	calls = 0
	out, err = indexAll(ok, bad, ok)(IndexCtx{})
	assert.ErrorContains(t, err, "no")
	assert.Assert(t, out == nil)
	assert.Equal(t, calls, 2)
}

func TestIndexedGroupsOrderByPosition(t *testing.T) {
	none := func(IndexCtx) ([]IndexEntry, error) { return nil, nil }
	root := covVocab{fnIndex: none, dbIndex: none}.root()
	root.Children = append(root.Children, &engine.Node{Group: true, Match: "empty"})
	assert.DeepEqual(t, indexedGroups(root), []string{"fn", "db"})
	assert.Assert(t, findGroup(root, "db") != nil)
	assert.Assert(t, findGroup(root, "nope") == nil)
	_, found := indexerOf(nil)
	assert.Assert(t, !found)
}

func TestAppendLinkKeepsOneOfEach(t *testing.T) {
	o := object.New[object.Refrence]()
	appendLink(o, "k", "a")
	appendLink(o, "k", "b")
	appendLink(o, "k", "a")
	assert.DeepEqual(t, o.Get("k"), []string{"a", "b"})
	o.Set("n", 5)
	appendLink(o, "n", "x")
	assert.DeepEqual(t, o.Get("n"), []string{"x"})
}

func covObj(t *testing.T, m map[string]any) object.Object[object.Refrence] {
	t.Helper()
	o := object.New[object.Refrence]()
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			assert.NilError(t, o.Child(k).Add(covObj(t, sub)))
			continue
		}
		o.Set(k, v)
	}
	return o
}

func TestScopeOfFindsTheChain(t *testing.T) {
	root := covObj(t, map[string]any{
		"space": map[string]any{
			"s1": map[string]any{"space": map[string]any{"s2": map[string]any{"name": "eu"}}},
		},
		"made": map[string]any{"m1": map[string]any{"name": "x"}},
	})
	s1, err := root.Fetch("space", "s1")
	assert.NilError(t, err)
	s2, err := s1.Fetch("space", "s2")
	assert.NilError(t, err)
	m1, err := root.Fetch("made", "m1")
	assert.NilError(t, err)

	containers := []string{"missing", "space", "made"}
	assert.DeepEqual(t, scopeOf(root, s1, containers), ScopeChain{{"space", "s1"}})
	assert.DeepEqual(t, scopeOf(root, s2, containers), ScopeChain{{"space", "s1"}, {"space", "s2"}})
	assert.DeepEqual(t, scopeOf(root, m1, containers), ScopeChain{{"made", "m1"}})
	assert.Assert(t, scopeOf(root, object.New[object.Refrence](), containers) == nil)
}

func TestAttrValues(t *testing.T) {
	inst := covObj(t, map[string]any{
		"one":   "x",
		"empty": "",
		"many":  []string{"a", "b"},
		"mixed": []any{"a", 3, "", "b"},
		"num":   7,
		"deep":  map[string]any{"leaf": "y", "list": []string{"z"}},
	})
	attr := func(name string, segs ...string) *engine.Attribute {
		return &engine.Attribute{Name: name, Segments: segs}
	}
	type testCase struct {
		a    *engine.Attribute
		vals []string
	}
	cases := []testCase{
		{attr("one"), []string{"x"}},
		{attr("empty"), nil},
		{attr("many"), []string{"a", "b"}},
		{attr("mixed"), []string{"a", "b"}},
		{attr("num"), nil},
		{attr("absent"), nil},
		{attr("deep-leaf", "deep", "leaf"), []string{"y"}},
		{attr("deep-list", "deep", "list"), []string{"z"}},
		{attr("nowhere", "nowhere", "leaf"), nil},
	}
	for _, c := range cases {
		t.Run(c.a.Name, func(t *testing.T) {
			assert.DeepEqual(t, attrValues(inst, c.a), c.vals)
		})
	}
}

func TestEmitAttrValidationsPerValue(t *testing.T) {
	v := covVocab{
		fnIndex: func(IndexCtx) ([]IndexEntry, error) { return nil, nil },
		fnAttrs: []*engine.Attribute{engine.StringSlice("aliases", engine.EmitValidation("alias", "aliasCheck"))},
	}
	files := covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\naliases: [p.com, q.com]\n",
	})
	_, vals, err := covCompile(t, v, files)
	assert.NilError(t, err)
	var got []string
	for _, nv := range vals {
		got = append(got, fmt.Sprint(nv.Key, "=", nv.Value, "@", nv.Context[ValidationScope]))
	}
	assert.DeepEqual(t, got, []string{"alias=p.com@<nil>", "alias=q.com@<nil>", "dns=b.com@[{space s1}]"})
}

func TestValidationsComeInOneOrder(t *testing.T) {
	v := covVocab{fnIndex: func(IndexCtx) ([]IndexEntry, error) { return nil, nil }}
	docs := map[string]string{}
	for i := range 12 {
		docs[fmt.Sprintf("/fn/g%d.yaml", i)] = fmt.Sprintf("id: g%d\nhost: h%02d.com\n", i, 11-i)
	}
	files := covWith(covProject, docs)
	_, first, err := covCompile(t, v, files)
	assert.NilError(t, err)
	assert.Assert(t, len(first) > 12)
	for range 5 {
		_, again, err := covCompile(t, v, files)
		assert.NilError(t, err)
		assert.DeepEqual(t, again, first)
	}
	for i := 1; i < len(first); i++ {
		before, after := first[i-1], first[i]
		assert.Assert(t, before.Key < after.Key || before.Key == after.Key && fmt.Sprint(before.Value) <= fmt.Sprint(after.Value),
			"%v before %v", before, after)
	}
}
