package session

import (
	"errors"
	"fmt"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"gotest.tools/v3/assert"
)

func TestCompleteAReferenceInTheScopeItsPathNames(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{
		"/job/top.yaml":                   "id: t\n",
		"/apps/a/job/near.yaml":           "id: n\n",
		"/apps/a/apps/in/job/deep.yaml":   "id: d\n",
		"/apps/a/apps/in/log/l.yaml":      "id: l\n",
		"/apps/a/apps/in/pipeline/p.yaml": "target:\n  kind: job\n",
		"/apps/b/job/far.yaml":            "id: f\n",
		"/pipeline/k.yaml":                "target:\n  kind: log\n",
		"/pipeline/unchosen.yaml":         "target: {}\n",
		"/pipeline/alien.yaml":            "target:\n  kind: nothing\n",
	})
	inner := []string{"apps", "a", "apps", "in", "pipeline", "p"}
	name := []string{"target", "name"}

	got, err := s.Complete(inner, name, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"deep", "/"})
	got, err = s.Complete(inner, name, "/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"/top", "/a/", "/b/"})
	got, err = s.Complete(inner, name, "/a/n")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"/a/near"})

	got, err = s.Complete([]string{"pipeline", "k"}, name, "a/in/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"a/in/l"})

	for _, nothing := range []string{"unchosen", "alien"} {
		got, err = s.Complete([]string{"pipeline", nothing}, name, "")
		assert.NilError(t, err)
		assert.DeepEqual(t, got, []string{})
	}

	assert.NilError(t, s.ValidateField(inner, name, "deep"))
	assert.NilError(t, s.ValidateField(inner, name, "/a/near"))
	assert.NilError(t, s.ValidateField(inner, name, "/top"))
	for _, elsewhere := range []string{"near", "top", "far", "/b/near"} {
		assert.ErrorContains(t, s.ValidateField(inner, name, elsewhere), `no job named "`+elsewhere+`" in scope`)
	}
	assert.NilError(t, s.ValidateField([]string{"pipeline", "k"}, name, "a/in/l"))
	assert.ErrorContains(t, s.ValidateField([]string{"pipeline", "k"}, name, "deep"), `no log named "deep"`)
	assert.NilError(t, s.ValidateField([]string{"pipeline", "unchosen"}, name, "anything"),
		"no kind chosen is nothing to check against")
}

func TestOwnScope(t *testing.T) {
	s := newSession(t, fullBindings(), nil)
	assert.Equal(t, s.ownScope([]string{"job", "j"}), "")
	assert.Equal(t, s.ownScope([]string{"apps", "a", "job", "j"}), "a")
	assert.Equal(t, s.ownScope([]string{"apps", "a", "apps", "b", "job", "j"}), "a/b")
	assert.Equal(t, newSession(t, Bindings{}, nil).ownScope([]string{"apps", "a", "job", "j"}), "")
}

func TestSetResourceWritesKeysInDeclaredOrder(t *testing.T) {
	doc := map[string]any{"zeta": 1, "job": "j", "alpha": 2, "mode": "fast", "absent": map[string]any{"b": 1, "a": 2}}
	var first string
	for range 20 {
		s := newSession(t, fullBindings(), nil)
		res := []string{"pipeline", "fresh"}
		assert.NilError(t, s.SetResource(res, doc))
		_, data, err := s.Serialize(res)
		assert.NilError(t, err)
		if first == "" {
			first = string(data)
			continue
		}
		assert.Equal(t, string(data), first)
	}
	assert.Equal(t, first, "mode: fast\njob: j\nabsent:\n    a: 2\n    b: 1\nalpha: 2\nzeta: 1\n")
}

func TestKeysInOrder(t *testing.T) {
	declared := [][]string{{"b", "y"}, {"a"}, {"b", "x"}, {"b"}}
	m := map[string]any{"a": 1, "b": 1, "c": 1, "0": 1}
	assert.DeepEqual(t, keysInOrder(m, nil, declared), []string{"b", "a", "0", "c"})
	assert.DeepEqual(t, keysInOrder(map[string]any{"x": 1, "y": 1, "z": 1}, []string{"b"}, declared), []string{"y", "x", "z"})
	assert.DeepEqual(t, keysInOrder(map[string]any{"q": 1, "p": 1}, nil, nil), []string{"p", "q"})
}

type moveCase struct {
	from, to []string
	want     string
}

func TestMove(t *testing.T) {
	const text = "# who runs it\nmode: fast # the quick one\nid: one\n"
	s := newSession(t, fullBindings(), map[string]string{
		"/pipeline/p.yaml":          text,
		"/pipeline/taken.yaml":      "id: t\n",
		"/apps/a/config.yaml":       "id: a\n",
		"/apps/a/job/j.yaml":        "id: j\n",
		"/apps/b/config.yaml":       "id: b\n",
		"/job/stays.yaml":           "id: s\n",
		"/apps/a/apps/c/x.yaml":     "id: x\n",
		"/pipeline/site.yaml":       "id: site\n",
		"/pipeline/site/index.html": "<h1>hi</h1>",
	})
	assert.NilError(t, s.Set([]string{"job", "stays"}, []string{"name"}, "pending"), "an edit not yet flushed survives")

	assert.NilError(t, s.Move([]string{"pipeline", "p"}, []string{"apps", "a", "pipeline", "q"}))
	assert.Assert(t, !s.Exists([]string{"pipeline", "p"}))
	at, data, err := s.Serialize([]string{"apps", "a", "pipeline", "q"})
	assert.NilError(t, err)
	assert.Equal(t, at, "apps/a/pipeline/q.yaml")
	assert.Equal(t, string(data), text)
	v, err := s.Get([]string{"job", "stays"}, []string{"name"})
	assert.NilError(t, err)
	assert.Equal(t, v, "pending")

	assert.NilError(t, s.Move([]string{"apps", "a"}, []string{"apps", "b", "apps", "a2"}))
	assert.Assert(t, !s.Exists([]string{"apps", "a"}))
	v, err = s.Get([]string{"apps", "b", "apps", "a2", "job", "j"}, []string{"id"})
	assert.NilError(t, err)
	assert.Equal(t, v, "j", "a scope moves with what it holds")
	names, err := s.Names("pipeline", "b/a2")
	assert.NilError(t, err)
	assert.DeepEqual(t, names, []string{"q"})

	assert.NilError(t, s.Move([]string{"pipeline", "site"}, []string{"pipeline", "shop"}))
	for at, want := range map[string]bool{
		"/pipeline/shop.yaml": true, "/pipeline/shop/index.html": true,
		"/pipeline/site.yaml": false, "/pipeline/site": false,
	} {
		there, err := fsys.Exists(s.fs, at)
		assert.NilError(t, err)
		assert.Equal(t, there, want, "a document and the folder beside it move together: %s", at)
	}

	for _, c := range []moveCase{
		{[]string{"pipeline", "ghost"}, []string{"pipeline", "g2"}, "does not exist"},
		{[]string{"pipeline", "taken"}, []string{"job", "stays"}, "already exists"},
		{[]string{"pipeline", "taken"}, []string{"job", "t"}, "changes its kind"},
		{[]string{"pipeline", "taken"}, []string{"apps", "nowhere", "pipeline", "t"}, `no scope "apps/nowhere"`},
		{[]string{"apps", "b"}, []string{"apps", "b", "apps", "b2"}, "inside itself"},
		{[]string{"pipeline"}, []string{"pipeline", "x"}, "not a resource address"},
		{[]string{"pipeline", "taken"}, []string{"pipeline"}, "not a resource address"},
		{[]string{"project"}, []string{"pipeline", "x"}, "does not exist"},
	} {
		assert.ErrorContains(t, s.Move(c.from, c.to), c.want)
	}

	fork, err := s.Fork()
	assert.NilError(t, err)
	assert.ErrorContains(t, fork.Move([]string{"pipeline", "taken"}, []string{"pipeline", "t2"}), "a fork cannot")
}

func TestSetResourceText(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{
		"/pipeline/p.yaml": "id: one\nmode: slow\n",
	})
	res := []string{"pipeline", "p"}
	assert.NilError(t, s.Set(res, []string{"mode"}, "fast"), "pending, then replaced")

	const text = "# typed in the editor\nmode: fast # kept\n\nid: one\n"
	assert.NilError(t, s.SetResourceText(res, []byte(text)))
	_, data, err := s.Serialize(res)
	assert.NilError(t, err)
	assert.Equal(t, string(data), text)
	v, err := s.Get(res, []string{"mode"})
	assert.NilError(t, err)
	assert.Equal(t, v, "fast", "the session reads what was written")

	fresh := []string{"apps", "n", "pipeline", "f"}
	assert.NilError(t, s.SetResourceText(fresh, []byte("id: f\n")))
	at, data, err := s.Serialize(fresh)
	assert.NilError(t, err)
	assert.Equal(t, at, "apps/n/pipeline/f.yaml")
	assert.Equal(t, string(data), "id: f\n")

	assert.NilError(t, s.SetResourceText(res, nil), "an empty document is one")
	ok, err := fsys.Exists(s.FS(), "/pipeline/p.yaml")
	assert.NilError(t, err)
	assert.Assert(t, ok)

	assert.ErrorContains(t, s.SetResourceText(res, []byte("- a\n- b\n")), "is a mapping")
	assert.ErrorContains(t, s.SetResourceText(res, []byte("id: p\n---\nid: q\n")), "one YAML document")
	assert.ErrorContains(t, s.SetResourceText(res, []byte("id: p\n---\n- x\n")), "one YAML document")
	_, data, err = s.Serialize(res)
	assert.NilError(t, err)
	assert.Equal(t, string(data), "", "a refused text leaves the document as it was")
	assert.ErrorContains(t, s.SetResourceText([]string{"pipeline"}, []byte("id: x\n")), "not a resource address")

	// Text that does not parse is kept as typed, as a file that does not is read.
	assert.NilError(t, s.SetResourceText(res, []byte("id: p\nmode: [fast\n")))
	broken := s.ValidateResource(res)
	assert.Equal(t, len(broken), 1, "%v", broken)
	assert.Equal(t, broken[0].Line, 2)
	assert.DeepEqual(t, broken[0].Field, []string{})
	_, err = s.Get(res, []string{"mode"})
	assert.ErrorContains(t, err, "parsing YAML")
	assert.NilError(t, s.SetResourceText(res, nil))

	fork, err := s.Fork()
	assert.NilError(t, err)
	assert.NilError(t, fork.SetResourceText(res, []byte("id: x # typed\nmode: slow\n")))
	v, err = fork.Get(res, []string{"mode"})
	assert.NilError(t, err)
	assert.Equal(t, v, "slow", "a fork reads the text it was given")
	_, data, err = s.Serialize(res)
	assert.NilError(t, err)
	assert.Equal(t, string(data), "", "and its parent does not, until Merge")
	assert.ErrorContains(t, fork.SetResourceText(res, []byte("- a\n")), "is a mapping")
	assert.NilError(t, fork.SetResourceText(res, []byte("id: x\nmode: [slow\n")), "a fork keeps text being typed")
	broken = fork.ValidateResource(res)
	assert.Equal(t, len(broken), 1, "%v", broken)
	assert.Equal(t, broken[0].Line, 2)
	assert.NilError(t, fork.SetResourceText(res, []byte("id: x # typed\nmode: slow\n")))
	assert.NilError(t, fork.Merge())
	_, data, err = s.Serialize(res)
	assert.NilError(t, err)
	assert.Equal(t, string(data), "id: x # typed\nmode: slow\n", "Merge carries the text as typed")

	fork, err = s.Fork()
	assert.NilError(t, err)
	assert.NilError(t, fork.SetResourceText(res, nil))
	assert.NilError(t, fork.Merge())
	_, data, err = s.Serialize(res)
	assert.NilError(t, err)
	assert.Equal(t, string(data), "", "an empty text empties the document")
}

func TestAnAddressHasNoEmptySegment(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{"/apps/a/config.yaml": "id: a\n"})
	for _, res := range [][]string{{"apps", "", "job", "j"}, {"job", ""}, {"", "j"}} {
		_, err := s.Location(res)
		assert.ErrorContains(t, err, "an empty segment")
		assert.ErrorContains(t, s.Set(res, []string{"id"}, "x"), "an empty segment")
	}
}

func TestResGroupThroughNestedScopes(t *testing.T) {
	s := newSession(t, fullBindings(), nil)
	assert.Equal(t, s.resGroup([]string{"apps", "a", "apps", "b", "config"}), "apps")
	assert.Equal(t, s.resGroup([]string{"apps", "a", "apps", "b", "job", "config"}), "job")
	assert.Equal(t, s.resGroup([]string{"apps", "a", "apps", "b"}), "apps")
}

// A reference the compile could not resolve comes back as its resource and field, and
// the session finds the document.
func TestLocatePlacesAReferenceByItsResource(t *testing.T) {
	s := newSession(t, fullBindings(), map[string]string{"/apps/a/config.yaml": "id: a\n", "/apps/a/job/near.yaml": "id: n\n"})
	ref := &interp.ReferenceError{Kind: "job", Scope: "a", Name: "near", Field: []string{"target", "name"}, Err: errors.New("no job")}

	var at *engine.LocatedError
	assert.Assert(t, errors.As(s.Locate(fmt.Errorf("compiling: %w", ref)), &at))
	assert.Equal(t, at.File, "/apps/a/job/near.yaml")
	assert.DeepEqual(t, at.Field, []string{"target", "name"})
	assert.ErrorContains(t, at, "no job")

	for _, unplaced := range []*interp.ReferenceError{
		{Kind: "nothing", Name: "near", Err: errors.New("x")},
		{Kind: "job", Err: errors.New("x")},
	} {
		assert.Equal(t, s.Locate(unplaced), error(unplaced))
	}
	plain := errors.New("plain")
	assert.Equal(t, s.Locate(plain), plain)
	assert.NilError(t, s.Locate(nil))
}

// A move writes again what it would break: a reference, a list of them, an entry filed
// under the old name, one in a list of blocks, a switch's, and what the moved writes.
func TestAMoveRewritesTheReferencesItWouldBreak(t *testing.T) {
	files := map[string]string{
		"/apps/a/config.yaml":           "id: a\n",
		"/apps/a/job/near.yaml":         "id: n\n",
		"/apps/a/pipeline/q.yaml":       "job: near\n",
		"/apps/a/apps/in/config.yaml":   "id: i\n",
		"/apps/a/apps/in/job/deep.yaml": "id: d\n",
		"/job/top.yaml":                 "id: t\n",
		"/pipeline/p.yaml": "job: top\njobs: [top, a/near, 7]\nuses:\n    top: {}\n    other: {name: a/near}\n    deep: {name: /a/in/deep}\n" +
			"steps:\n    - job: /a/near\n    - plain\ntarget: {kind: job, name: a/near}\nnote: x\n",
	}
	type want struct {
		res, field []string
		is         any
	}
	type moveCase struct {
		name     string
		from, to []string
		want     []want
	}
	p := []string{"pipeline", "p"}
	for _, c := range []moveCase{
		{"a scope", []string{"apps", "a"}, []string{"apps", "b"}, []want{
			{p, []string{"jobs"}, []any{"top", "b/near", 7}},
			{p, []string{"uses", "other", "name"}, "b/near"},
			{p, []string{"uses", "deep", "name"}, "/b/in/deep"},
			{p, []string{"steps", "0", "job"}, "/b/near"},
			{p, []string{"target", "name"}, "b/near"},
			{p, []string{"job"}, "top"},
			{[]string{"apps", "b", "pipeline", "q"}, []string{"job"}, "near"},
		}},
		{"a resource", []string{"job", "top"}, []string{"job", "peak"}, []want{
			{p, []string{"job"}, "peak"},
			{p, []string{"jobs"}, []any{"peak", "a/near", 7}},
			{p, []string{"uses", "top", "name"}, "peak"},
		}},
		{"what the moved writes", []string{"apps", "a", "pipeline", "q"}, []string{"pipeline", "q"}, []want{
			{[]string{"pipeline", "q"}, []string{"job"}, "a/near"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newSession(t, fullBindings(), files)
			assert.NilError(t, s.Move(c.from, c.to))
			for _, w := range c.want {
				got, err := s.Get(w.res, w.field)
				assert.NilError(t, err, "%v %v", w.res, w.field)
				assert.DeepEqual(t, got, w.is)
			}
		})
	}
}
