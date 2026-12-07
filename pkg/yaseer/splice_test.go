package seer

import (
	"errors"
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
