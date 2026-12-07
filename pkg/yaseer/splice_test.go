package seer

import (
	"errors"
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"gopkg.in/yaml.v3"
	"gotest.tools/v3/assert"
)

// edited is src after edit runs on its document and the seer syncs.
func edited(t *testing.T, src string, edit func(doc *Query)) string {
	t.Helper()
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/doc.yaml", []byte(src), 0o644))
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)
	edit(s.Get("doc").Document())
	assert.NilError(t, s.Sync())
	out, err := fs.ReadFile("/doc.yaml")
	assert.NilError(t, err)
	return string(out)
}

const pkgDoc = `id: 468107a2
# what it is
description: the api's handlers
wasm: {}
source: services/api   # where
build:
    steps:
        - name: build
          image: taubyte/go-wasi:v2
          commands:
              - go build -o api.wasm .

        - name: test
          image: "taubyte/go-wasi:v2"
          commands: [go test ./...]
tags: [a, b]
`

type spliceCase struct {
	name string
	edit func(doc *Query)
	want string
}

func TestSyncSplicesEditsIntoTheSource(t *testing.T) {
	steps := func(doc *Query) *Query { return doc.Get("build").Get("steps") }
	for _, c := range []spliceCase{
		{"a scalar beside an untouched list keeps the list as written",
			func(doc *Query) { assert.NilError(t, doc.Get("description").Set("changed").Commit()) },
			`id: 468107a2
# what it is
description: changed
wasm: {}
source: services/api   # where
build:
    steps:
        - name: build
          image: taubyte/go-wasi:v2
          commands:
              - go build -o api.wasm .

        - name: test
          image: "taubyte/go-wasi:v2"
          commands: [go test ./...]
tags: [a, b]
`},
		{"a key added lands at the end, the rest as written",
			func(doc *Query) { assert.NilError(t, doc.Get("output").Set("api.wasm").Commit()) },
			pkgDoc + "output: api.wasm\n"},
		{"a key deleted takes its lines and its comment with it",
			func(doc *Query) { assert.NilError(t, doc.Get("description").Delete().Commit()) },
			`id: 468107a2
wasm: {}
source: services/api   # where
build:
    steps:
        - name: build
          image: taubyte/go-wasi:v2
          commands:
              - go build -o api.wasm .

        - name: test
          image: "taubyte/go-wasi:v2"
          commands: [go test ./...]
tags: [a, b]
`},
		{"one item of a list of blocks changed leaves the others as written",
			func(doc *Query) {
				assert.NilError(t, steps(doc).Set([]any{
					map[string]any{"name": "build", "image": "taubyte/go-wasi:v3", "commands": []any{"go build -o api.wasm ."}},
					map[string]any{"name": "test", "image": "taubyte/go-wasi:v2", "commands": []any{"go test ./..."}},
				}).Commit())
			},
			`id: 468107a2
# what it is
description: the api's handlers
wasm: {}
source: services/api   # where
build:
    steps:
        - name: build
          image: taubyte/go-wasi:v3
          commands:
              - go build -o api.wasm .

        - name: test
          image: "taubyte/go-wasi:v2"
          commands: [go test ./...]
tags: [a, b]
`},
		{"a flow list keeps its flow style",
			func(doc *Query) { assert.NilError(t, doc.Get("tags").Set([]string{"a", "b", "c"}).Commit()) },
			`id: 468107a2
# what it is
description: the api's handlers
wasm: {}
source: services/api   # where
build:
    steps:
        - name: build
          image: taubyte/go-wasi:v2
          commands:
              - go build -o api.wasm .

        - name: test
          image: "taubyte/go-wasi:v2"
          commands: [go test ./...]
tags: [a, b, c]
`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := edited(t, pkgDoc, c.edit)
			if c.want != "" {
				assert.Equal(t, got, c.want)
			}
			var v map[string]any
			assert.NilError(t, yaml.Unmarshal([]byte(got), &v), got)
		})
	}
}

func TestAListItemChangedIsTheOnlyOneEncoded(t *testing.T) {
	got := edited(t, pkgDoc, func(doc *Query) {
		assert.NilError(t, doc.Get("build").Get("steps").Set([]any{
			map[string]any{"name": "lint", "image": "golangci"},
			map[string]any{"name": "build", "image": "taubyte/go-wasi:v2", "commands": []any{"go build -o api.wasm ."}},
		}).Commit())
	})
	var v struct {
		Build struct {
			Steps []struct{ Name, Image string } `yaml:"steps"`
		} `yaml:"build"`
	}
	assert.NilError(t, yaml.Unmarshal([]byte(got), &v), got)
	assert.Equal(t, len(v.Build.Steps), 2)
	assert.Equal(t, v.Build.Steps[0].Name, "lint")
	assert.Equal(t, v.Build.Steps[1].Name, "build")
}

func TestSpliceKeepsWhatAnEqualValueWouldReencode(t *testing.T) {
	const src = "a: 1\nlist:\n      - x   # odd indent\n      - y\nb: 2\n"
	got := edited(t, src, func(doc *Query) { assert.NilError(t, doc.Get("b").Set(3).Commit()) })
	assert.Equal(t, got, "a: 1\nlist:\n      - x   # odd indent\n      - y\nb: 3\n")
}

func TestSpliceKeepsTheSpacingAfterAPairItReencodes(t *testing.T) {
	const src = "a: 1\n\n# the second part\nb: 2\n"
	got := edited(t, src, func(doc *Query) { assert.NilError(t, doc.Get("a").Set(5).Commit()) })
	assert.Equal(t, got, "a: 5\n\n# the second part\nb: 2\n")
}

func TestSpliceWithoutATrailingNewline(t *testing.T) {
	got := edited(t, "a: 1\nb: 2", func(doc *Query) { assert.NilError(t, doc.Get("c").Set(3).Commit()) })
	assert.Equal(t, got, "a: 1\nb: 2\nc: 3\n")
}

func TestSpliceFallsBackToEncodingTheWholeDocument(t *testing.T) {
	got := edited(t, "{a: 1, b: 2}\n", func(doc *Query) { assert.NilError(t, doc.Get("b").Set(3).Commit()) })
	var v map[string]int
	assert.NilError(t, yaml.Unmarshal([]byte(got), &v))
	assert.DeepEqual(t, v, map[string]int{"a": 1, "b": 3})

	got = edited(t, "", func(doc *Query) { assert.NilError(t, doc.Get("a").Set(1).Commit()) })
	assert.Equal(t, got, "a: 1\n")

	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "a"}, {Kind: yaml.ScalarNode, Value: "1"},
	}}}}
	out, err := splice([]byte("a: [unclosed\n"), doc)
	assert.NilError(t, err)
	assert.Equal(t, string(out), "a: 1\n")
}

func TestSpliceRefusesALayoutItCannotFollow(t *testing.T) {
	s := splicer{lines: [][]byte{[]byte("a:\n"), []byte("  x\n")}}
	seq := &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{{Kind: yaml.ScalarNode, Value: "x", Line: 2, Column: 3}}}
	assert.Equal(t, s.dashColumn(seq), -1)
	assert.Equal(t, s.itemStart(seq.Content[0], 0), -1)
	assert.ErrorIs(t, s.sequence(seq, seq, 2), errNoBase)
	seq.Content[0].Line = 9
	assert.Equal(t, s.dashColumn(seq), -1)
}

func TestANewListTakesTheStyleTheDocumentWritesListsIn(t *testing.T) {
	const flow = "database:\n    orders:\n        ops: [get, put]\nsecret:\n    stripe:\n        ops: [get]\n"
	got := edited(t, flow, func(doc *Query) {
		assert.NilError(t, doc.Get("storage").Get("receipts").Get("ops").Set([]string{"get"}).Commit())
	})
	assert.Equal(t, got, flow+"storage:\n    receipts:\n        ops: [get]\n")

	const block = "steps:\n    - a\n    - b\nname: x\n"
	got = edited(t, block, func(doc *Query) { assert.NilError(t, doc.Get("tags").Set([]string{"t"}).Commit()) })
	assert.Equal(t, got, block+"tags:\n    - t\n")
}

func TestAQueryNamesTheDocumentThatDoesNotParse(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/bad.yaml", []byte("id: x\npackage: [api-code\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/good.yaml", []byte("id: x\n"), 0o644))
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)

	bad := s.Get("bad").Document().Get("id")
	var parse *YAMLError
	assert.Assert(t, errors.As(bad.Unreadable(), &parse))
	assert.Equal(t, parse.FilePath, "/bad.yaml")
	assert.Assert(t, parse.Line > 0)
	var v any
	assert.Assert(t, errors.As(bad.Value(&v), &parse), "a read says why it failed")

	assert.NilError(t, s.Get("good").Document().Get("id").Unreadable())
	assert.NilError(t, s.Get("good").Document().Get("nope").Unreadable(), "absent is no parse error")
}

func TestAQuerySaysItsPathInsideItsDocument(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.MkdirAll("/function", 0o755))
	assert.NilError(t, fs.WriteFile("/function/f.yaml", []byte("execution:\n    timeout: 5s\n"), 0o644))
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)

	assert.DeepEqual(t, s.Get("function").Get("f").Get("execution").Get("timeout").Keys(), []string{"execution", "timeout"})
	assert.Assert(t, s.Get("function").Get("f").Keys() == nil, "the document itself is at no key")
	assert.Assert(t, s.Get("function").Keys() == nil, "a folder is in no document")
	assert.Assert(t, s.Get("function").Get("f").Get("nope").Keys() == nil, "what does not resolve has no path")
}

// A document and a folder of one name are one entry, the document: the folder is what
// it keeps beside it. Reads and writes reach the document, and the folder stays.
func TestADocumentWinsOverAFolderOfItsName(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.MkdirAll("/website/site/assets", 0o755))
	assert.NilError(t, fs.WriteFile("/website/site.yaml", []byte("id: x\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/website/site/index.html", []byte("<h1>hi</h1>"), 0o644))
	assert.NilError(t, fs.WriteFile("/website/site/assets/app.yaml", []byte("a: b\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/website/other.yaml", []byte("id: y\n"), 0o644))
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)

	names, err := s.Get("website").List()
	assert.NilError(t, err)
	assert.DeepEqual(t, names, []string{"other", "site"})
	root, err := s.List()
	assert.NilError(t, err)
	assert.DeepEqual(t, root, []string{"website"})

	var id string
	assert.NilError(t, s.Get("website").Get("site").Get("id").Value(&id))
	assert.Equal(t, id, "x")

	assert.NilError(t, s.Get("website").Get("site").Get("id").Set("z").Commit())
	assert.NilError(t, s.Sync())
	raw, err := fs.ReadFile("/website/site.yaml")
	assert.NilError(t, err)
	assert.Equal(t, string(raw), "id: z\n")
	raw, err = fs.ReadFile("/website/site/index.html")
	assert.NilError(t, err)
	assert.Equal(t, string(raw), "<h1>hi</h1>")
}

// A document that does not parse is placed on the line that breaks, whichever of yaml's
// parser and scanner refused it.
func TestAParseErrorNamesTheLineThatBreaks(t *testing.T) {
	type parseCase struct {
		text string
		line int
	}
	for _, c := range []parseCase{
		{"id: x\ndescription: d\npackage: [api-code\n", 3},
		{"id: x\nmap: {a: b\nnext: c\n", 2},
		{"id: x\nkey: a: b\n", 2},
		{"id: x\n\tbad: tab\n", 2},
	} {
		fs := fsys.NewMem()
		assert.NilError(t, fs.WriteFile("/bad.yaml", []byte(c.text), 0o644))
		s, err := New(VirtualFS(fs, "/"))
		assert.NilError(t, err)
		var parse *YAMLError
		assert.Assert(t, errors.As(s.Get("bad").Document().Get("id").Unreadable(), &parse), c.text)
		assert.Equal(t, parse.Line, c.line, "%q: %v", c.text, parse.Err)
		assert.Assert(t, !strings.Contains(parse.Error(), "yaml:"), "the message names no line of its own: %s", parse.Error())
	}
}

// At answers the value written at a position: a key, its value or a line under it is
// the key's, and a line no deeper than a key is the mapping holding it.
func TestAPositionIsTheValueWrittenThere(t *testing.T) {
	type atCase struct {
		line, column int
		want         []string
	}
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/f.yaml", []byte(
		"id: x\n"+ // 1
			"execution:\n"+ // 2
			"    timeout: 5s\n"+ // 3
			"\n"+ // 4
			"steps:\n"+ // 5
			"  - name: a\n"+ // 6
			"    image: b\n"+ // 7
			"\n"+ // 8
			"ops: [get, put]\n"+ // 9
			"note: |\n"+ // 10
			"    one\n"+ // 11
			"    two\n"), 0o644)) // 12
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)
	doc := s.Get("f").Document()
	for _, c := range []atCase{
		{1, 1, []string{"id"}},
		{1, 5, []string{"id"}},
		{2, 3, []string{"execution"}},
		{3, 5, []string{"execution", "timeout"}},
		{3, 14, []string{"execution", "timeout"}},
		{4, 5, []string{"execution"}},
		{4, 1, []string{}},
		{6, 7, []string{"steps", "0", "name"}},
		{7, 5, []string{"steps", "0", "image"}},
		{8, 3, []string{"steps"}},
		{9, 7, []string{"ops", "0"}},
		{9, 12, []string{"ops", "1"}},
		{11, 5, []string{"note"}},
		{13, 1, []string{}},
	} {
		assert.DeepEqual(t, doc.At(c.line, c.column), c.want)
	}
	assert.Assert(t, s.Get("nothing").Document().At(1, 1) == nil)
}

// A line is placed by where its text starts, not where the cursor is on it: a comment
// or a key being typed at a key's indentation is a sibling of that key.
func TestALineIsPlacedByItsIndentation(t *testing.T) {
	type atCase struct {
		line, column int
		want         []string
	}
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/f.yaml", []byte(
		"database:\n"+ // 1
			"    orders: {}\n"+ // 2
			"    # a note\n"+ // 3
			"cache:\n"+ // 4
			"steps:\n"+ // 5
			"  - name: a\n"+ // 6
			"  # next\n"), 0o644)) // 7
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)
	doc := s.Get("f").Document()
	for _, c := range []atCase{
		{3, 9, []string{"database"}},
		{3, 5, []string{"database"}},
		{2, 7, []string{"database", "orders"}},
		{4, 8, []string{"cache"}},
		{7, 5, []string{"steps"}},
	} {
		assert.DeepEqual(t, doc.At(c.line, c.column), c.want)
	}
}

// A document that does not parse is placed from the lines before its break that do: a
// key being typed, with no colon yet, is in the mapping it is indented in.
func TestAPositionInADocumentThatDoesNotParse(t *testing.T) {
	type brokenCase struct {
		text         string
		line, column int
		want         []string
	}
	for _, c := range []brokenCase{
		{"id: x\ndatabase:\n    orders: {}\n    or\ncache: {}\n", 4, 7, []string{"database"}},
		{"id: x\ndatabase:\n    orders: {}\n    or\ncache: {}\n", 3, 7, []string{"database", "orders"}},
		{"id: x\ndatabase:\n    or\n", 3, 7, []string{"database"}},
		{"id: x\npackage: [api\nname: y\n", 1, 2, []string{"id"}},
		{"id: x\npackage: [api\nname: y\n", 2, 3, []string{}},
		{"id: x\nna\n", 2, 2, []string{}},
		{"[\n", 1, 1, []string{}},
		{"# only a note\n[\n", 2, 1, []string{}},
	} {
		fs := fsys.NewMem()
		assert.NilError(t, fs.WriteFile("/bad.yaml", []byte(c.text), 0o644))
		s, err := New(VirtualFS(fs, "/"))
		assert.NilError(t, err)
		assert.DeepEqual(t, s.Get("bad").Document().At(c.line, c.column), c.want)
	}
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/bad.yaml", []byte("id: x\nna\n"), 0o644))
	s, err := New(VirtualFS(fs, "/"))
	assert.NilError(t, err)
	assert.Assert(t, s.Get("bad").Document().Get("id").At(1, 1) == nil, "a query into a broken document reaches nothing")
	assert.Assert(t, s.Get("missing").Document().At(1, 1) == nil)
}

// A value changed deep inside a list item rewrites that value alone: the item keeps its
// dash, its other keys and every indentation as written.
func TestAValueChangedInsideAListItemKeepsItsIndentation(t *testing.T) {
	const routes = `routes:
    - path: /
      match: prefix
      handler:
          function:
              name: checkout
    # the second
    - path: /b
      handler:
          function:
              name: other
`
	got := edited(t, routes, func(doc *Query) {
		assert.NilError(t, doc.Get("routes").Get("0").Get("handler").Get("function").Get("name").Set("buy").Commit())
	})
	assert.Equal(t, got, strings.Replace(routes, "name: checkout", "name: buy", 1))

	got = edited(t, routes, func(doc *Query) {
		assert.NilError(t, doc.Get("routes").Get("1").Get("handler").Get("function").Get("name").Set("else").Commit())
	})
	assert.Equal(t, got, strings.Replace(routes, "name: other", "name: else", 1))
}

// A document written whole lands as given, mends one that does not parse, and is
// carried by the WAL; one removed takes the folder it keeps beside it.
func TestADocumentIsWrittenWholeAndRemovedUnread(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, fs.MkdirAll("/function/f/assets", 0o755))
	assert.NilError(t, fs.WriteFile("/function/f.yaml", []byte("id: x\npackage: [p\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/function/f/assets/a.txt", []byte("a"), 0o644))
	s, err := New(VirtualFS(fs, "/"), WithWAL(".wal"))
	assert.NilError(t, err)

	const text = "# kept\nid: x\npackage: p   # as typed\n"
	assert.NilError(t, s.Get("function").WriteDocument("f", []byte(text)).Commit())
	var pkg string
	assert.NilError(t, s.Get("function").Get("f").Get("package").Value(&pkg))
	assert.Equal(t, pkg, "p")

	// A fresh seer replays the frame, which writes the same text again.
	assert.NilError(t, fs.WriteFile("/function/f.yaml", []byte("id: x\npackage: [p\n"), 0o644))
	_, err = New(VirtualFS(fs, "/"), WithWAL(".wal"))
	assert.NilError(t, err)
	raw, err := fs.ReadFile("/function/f.yaml")
	assert.NilError(t, err)
	assert.Equal(t, string(raw), text)

	s, err = New(VirtualFS(fs, "/"))
	assert.NilError(t, err)
	assert.NilError(t, fs.WriteFile("/function/f.yaml", []byte("id: x\npackage: [p\n"), 0o644))
	assert.NilError(t, s.Get("function").RemoveDocument("f").Commit())
	for _, gone := range []string{"/function/f.yaml", "/function/f"} {
		_, err := fs.Stat(gone)
		assert.Assert(t, err != nil, "%s outlived its removal", gone)
	}
	assert.NilError(t, s.Get("function").RemoveDocument("never").Commit(), "removing what is not there is no error")
	assert.ErrorContains(t, s.Get("function").WriteDocument("f", nil).Value(new(any)), "read")
}
