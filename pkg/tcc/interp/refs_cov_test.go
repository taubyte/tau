package interp

import (
	"testing"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/object"
	"gotest.tools/v3/assert"
)

func covFn(t *testing.T, flat map[string]any, path ...string) map[string]any {
	t.Helper()
	var cur any = flat
	if inner, ok := flat[ProjectKey]; ok {
		cur = inner
	}
	for _, p := range path {
		m, ok := cur.(map[string]any)
		assert.Assert(t, ok, "%v at %q", path, p)
		cur = m[p]
	}
	m, ok := cur.(map[string]any)
	assert.Assert(t, ok, "%v is %#v", path, cur)
	return m
}

func TestRefsResolveExactlyWhereTheirPathSays(t *testing.T) {
	near := map[string]string{"/space/shop/space/eu/db/near.yaml": "id: d3\n"}
	flat, _, err := covCompile(t, covVocab{}, covWith(covProject, covWith(near, map[string]string{
		"/space/shop/fn/b.yaml":          "id: f2\nstore: local\nreads: [local]\n",
		"/space/shop/space/eu/fn/c.yaml": "id: f3\nreads: [/orders]\n",
		"/fn/a.yaml":                     "id: f1\nstore: shop/eu/near\n",
		"/space/empty/fn/e.yaml":         "id: f4\nreads: [/shop/local, /orders]\n",
		"/space/shop/fn/g.yaml":          "id: f5\nreads: [eu/near]\n",
	})))
	assert.NilError(t, err)

	assert.Equal(t, covFn(t, flat, "fn", "f1")["store"], "d3", "relative from the root")
	b := covFn(t, flat, "space", "s1", "fn", "f2")
	assert.Equal(t, b["store"], "d2", "no scope written is its own")
	assert.DeepEqual(t, b["reads"], []string{"d2"})
	assert.DeepEqual(t, covFn(t, flat, "space", "s1", "space", "s2", "fn", "f3")["reads"], []string{"d1"})
	assert.DeepEqual(t, covFn(t, flat, "space", "s3", "fn", "f4")["reads"], []string{"d2", "d1"})
	assert.DeepEqual(t, covFn(t, flat, "space", "s1", "fn", "f5")["reads"], []string{"d3"})

	for file, doc := range map[string]string{
		"/space/shop/fn/b.yaml":          "id: f2\nreads: [orders]\n",
		"/space/shop/space/eu/fn/c.yaml": "id: f3\nreads: [local]\n",
		"/space/empty/fn/e.yaml":         "id: f4\nreads: [shop/local]\n",
		"/fn/a.yaml":                     "id: f1\nstore: local\n",
	} {
		_, _, err := covCompile(t, covVocab{}, covWith(covProject, map[string]string{file: doc}))
		assert.ErrorContains(t, err, "no db named", "%s is never found outside its scope", file)
	}
}

func TestRefToANameThatDoesNotExist(t *testing.T) {
	for doc, want := range map[string]string{
		"id: f1\nstore: ghost\n":   `resolving store: no db named "ghost" in the project root`,
		"id: f1\nreads: [ghost]\n": `resolving reads: no db named "ghost" in the project root`,
	} {
		_, _, err := covCompile(t, covVocab{}, covWith(covProject, map[string]string{"/fn/a.yaml": doc}))
		assert.ErrorContains(t, err, want, doc)
	}
	_, _, err := covCompile(t, covVocab{}, covWith(covProject, map[string]string{
		"/space/shop/fn/b.yaml": "id: f2\nstore: /nowhere/local\n",
	}))
	assert.ErrorContains(t, err, `no db named "local" in /nowhere`)
}

func TestRefBlankAndByName(t *testing.T) {
	v := covVocab{fnAttrs: []*engine.Attribute{
		engine.String("blank", engine.Ref("db")),
		engine.StringSlice("named", engine.Ref("db", engine.ByName())),
	}}
	files := covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\nblank: ''\nnamed: [orders]\n",
	})
	flat, _, err := covCompile(t, v, files)
	assert.NilError(t, err)
	a := covFn(t, flat, "fn", "f1")
	assert.Equal(t, a["blank"], "", "an empty reference names nothing")
	assert.DeepEqual(t, a["named"], []string{"orders"})
}

func TestRefAtASegmentedPath(t *testing.T) {
	v := covVocab{fnAttrs: []*engine.Attribute{
		engine.String(engine.Key("conn", "db"), engine.Path("conn", "db"), engine.Ref("db")),
	}}
	flat, _, err := covCompile(t, v, covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\nconn:\n    db: orders\n",
	}))
	assert.NilError(t, err)
	got := covFn(t, flat, "fn", "f1")
	conn, ok := got["conn"].(map[string]any)
	assert.Assert(t, ok, "%#v", got)
	assert.Equal(t, conn["db"], "d1")

	flat, _, err = covCompile(t, v, covProject)
	assert.NilError(t, err)
	_, has := covFn(t, flat, "fn", "f1")["conn"]
	assert.Assert(t, !has, "nothing to resolve when the parent block is absent")
}

func TestRefInsideANestedGroup(t *testing.T) {
	v := covVocab{fnExtra: []any{engine.Nested(engine.DefineGroup("uses", engine.DefineIter([]*engine.Attribute{
		engine.String("db", engine.Ref("db")),
	})))}}
	flat, _, err := covCompile(t, v, covWith(covProject, map[string]string{
		"/space/shop/fn/b.yaml": "id: f2\nuses:\n    main:\n        db: local\n    fallback:\n        db: /orders\n",
	}))
	assert.NilError(t, err)
	uses := covFn(t, flat, "space", "s1", "fn", "f2", "uses")
	assert.Equal(t, uses["main"].(map[string]any)["db"], "d2")
	assert.Equal(t, uses["fallback"].(map[string]any)["db"], "d1")

	_, _, err = covCompile(t, v, covWith(covProject, map[string]string{
		"/fn/a.yaml": "id: f1\nuses:\n    main:\n        db: ghost\n",
	}))
	assert.ErrorContains(t, err, `no db named "ghost"`)
}

func TestCollectRefAttrs(t *testing.T) {
	attrs := []*engine.Attribute{
		engine.String("plain"),
		engine.String("one", engine.Ref("db")),
		engine.StringSlice("many", engine.Ref("db")),
		engine.StringSlice("byname", engine.Ref("db", engine.ByName())),
		engine.String(engine.Key("conn", "db"), engine.Path("conn", "db"), engine.Ref("db")),
	}
	var got []string
	for _, r := range collectRefAttrs(attrs) {
		kind := "one"
		if r.list {
			kind = "list"
		}
		got = append(got, r.name()+":"+kind+":"+r.spec.Group)
	}
	assert.DeepEqual(t, got, []string{"one:one:db", "many:list:db", "conn/db:one:db"})

	// A ByName reference is followed, though never rewritten.
	got = nil
	for _, r := range refAttrsOf(attrs) {
		got = append(got, r.name())
	}
	assert.DeepEqual(t, got, []string{"one", "many", "byname", "conn/db"})
}

func TestRefOfTheWrongShape(t *testing.T) {
	o := covObj(t, map[string]any{"one": []string{"x"}, "many": "x"})
	one := refAttr{segments: []string{"one"}, spec: engine.RefSpec{Group: "db"}}
	many := refAttr{segments: []string{"many"}, list: true, spec: engine.RefSpec{Group: "db"}}
	missing := refAttr{segments: []string{"no", "where"}, spec: engine.RefSpec{Group: "db"}}
	sel := covSel(t, o)
	r := &resolveRefs{nameField: "name", log: &edgeLog{}}
	assert.ErrorContains(t, r.resolveRefAttr(nil, sel, one, holder{}), "one is not a string")
	assert.ErrorContains(t, r.resolveRefAttr(nil, sel, many, holder{}), "many is not a []string")
	assert.NilError(t, r.resolveRefAttr(nil, sel, missing, holder{}), "an absent parent is nothing to resolve")

	byName := refAttr{segments: []string{"one"}, spec: engine.RefSpec{Group: "db", ByName: true}}
	assert.NilError(t, r.resolveRefAttr(nil, sel, byName, holder{}), "a ByName reference of the wrong shape is followed to nothing")
	assert.Equal(t, len(r.log.edges), 0)
}

func covSel(t *testing.T, o object.Object[object.Refrence]) object.Selector[object.Refrence] {
	t.Helper()
	parent := object.New[object.Refrence]()
	assert.NilError(t, parent.Child("x").Add(o))
	return parent.Child("x")
}

func TestAReferenceIsGivenBackTheShortestWay(t *testing.T) {
	for _, c := range [][3]string{
		{"", "orders", "orders"},
		{"", "shop/orders", "shop/orders"},
		{"shop", "shop/orders", "orders"},
		{"shop", "shop/eu/near", "eu/near"},
		{"shop", "orders", "/orders"},
		{"shop/eu", "shop/local", "/shop/local"},
		{"shop", "shopping/x", "/shopping/x"},
	} {
		assert.Equal(t, spell(c[0], c[1]), c[2], "from %q", c[0])
	}
}
