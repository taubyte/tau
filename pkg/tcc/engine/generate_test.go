package engine

import (
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gotest.tools/v3/assert"
)

func TestDeriveIsPureAndGenerateIsNot(t *testing.T) {
	const id = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"

	a, err := Derive(DeriveDNSLabel, id)
	assert.NilError(t, err)
	b, err := Derive(DeriveDNSLabel, id)
	assert.NilError(t, err)
	assert.Equal(t, a, b, "a derivation that is not reproducible is not a derivation")

	g1, err := Generate(GenUUID, id)
	assert.NilError(t, err)
	g2, err := Generate(GenUUID, id)
	assert.NilError(t, err)
	assert.Assert(t, g1 != g2, "a generator that reproduces its output would mint colliding ids")
}

func TestDeriveDNSLabelShape(t *testing.T) {
	label, err := Derive(DeriveDNSLabel, "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192")
	assert.NilError(t, err)
	assert.Equal(t, len(label), dnsLabelLength)
	assert.Equal(t, label, strings.ToLower(label), "case cannot carry information in DNS")
	for _, r := range label {
		ok := (r >= 'a' && r <= 'z') || (r >= '2' && r <= '7')
		assert.Assert(t, ok, "label %q has %q, which base32 does not produce", label, r)
	}

	_, err = Derive(DeriveDNSLabel)
	assert.ErrorContains(t, err, "needs an identifier")
	_, err = Derive("no-such-derivation", "x")
	assert.ErrorContains(t, err, "unknown derivation")
}

func TestRequiredWhenReadsAKeysBranch(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			String("kind", Path("engine", Either("local", "remote")), Captures()),
			String("host", Path("engine", "remote", "host"), RequiredWhen("kind", "remote")),
		})),
	))

	type testCase struct{ name, doc, wantErr string }
	for _, tc := range []testCase{
		{"branch that requires it, missing", "id: one\nengine:\n    remote: {}\n", "required attribute 'engine/remote/host'"},
		{"branch that requires it, present", "id: one\nengine:\n    remote:\n        host: h\n", ""},
		{"the other branch", "id: one\nengine:\n    local: {}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
			assert.NilError(t, fs.WriteFile("/things/one.yaml", []byte(tc.doc), 0o644))
			e, err := New(schema, yaseer.VirtualFS(fs, "/"))
			assert.NilError(t, err)
			_, err = e.Process()
			if tc.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestRequiredWhenWithNoValuesNeedsTheSiblingSet(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			String(Key("memory", "embedder")),
			Int(Key("memory", "size"), RequiredWhen(Key("memory", "embedder"))),
			Int(Key("memory", "slots"), DefaultWhen(Key("memory", "embedder")), Default(4)),
		})),
	))

	type testCase struct{ name, doc, wantErr string }
	for _, tc := range []testCase{
		{"set, missing", "id: one\nmemory:\n    embedder: e\n", "required attribute 'memory/size'"},
		{"set, present", "id: one\nmemory:\n    embedder: e\n    size: 2\n", ""},
		{"not set", "id: one\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
			assert.NilError(t, fs.WriteFile("/things/one.yaml", []byte(tc.doc), 0o644))
			e, err := New(schema, yaseer.VirtualFS(fs, "/"))
			assert.NilError(t, err)
			obj, err := e.Process()
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NilError(t, err)
			memory, err := obj.Fetch("things", "one", "memory")
			if tc.name == "not set" {
				assert.Assert(t, err != nil, "nothing set, no default written")
				return
			}
			assert.NilError(t, err)
			assert.Equal(t, memory.Get("slots"), 4)
		})
	}
	assert.Assert(t, ConditionSpec{}.Holds("x"))
	assert.Assert(t, !ConditionSpec{}.Holds(""))
	assert.Assert(t, !ConditionSpec{In: []string{"a"}}.Holds("x"))
}

func TestABlankStringIsItsDefault(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			String("zone", Default("UTC")),
			String("note"),
		})),
	))
	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/things/one.yaml", []byte("id: one\nzone: \"\"\nnote: \"\"\n"), 0o644))
	e, err := New(schema, yaseer.VirtualFS(fs, "/"))
	assert.NilError(t, err)
	obj, err := e.Process()
	assert.NilError(t, err)
	one, err := obj.Fetch("things", "one")
	assert.NilError(t, err)
	assert.Equal(t, one.Get("zone"), "UTC")
	assert.Equal(t, one.Get("note"), "", "with no default a blank stays blank")
}

func TestNotBelowRefusesACeilingUnderItsFloor(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			Int(Key("scale", "min")),
			Int(Key("scale", "max"), NotBelow(Key("scale", "min"))),
		})),
	))

	type testCase struct{ name, doc, wantErr string }
	for _, tc := range []testCase{
		{"under", "id: one\nscale:\n    min: 3\n    max: 2\n", "attribute 'scale/max' is 2, below its 'scale/min' of 3"},
		{"equal", "id: one\nscale:\n    min: 2\n    max: 2\n", ""},
		{"over", "id: one\nscale:\n    min: 0\n    max: 4\n", ""},
		{"no floor written", "id: one\nscale:\n    max: 1\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
			assert.NilError(t, fs.WriteFile("/things/one.yaml", []byte(tc.doc), 0o644))
			e, err := New(schema, yaseer.VirtualFS(fs, "/"))
			assert.NilError(t, err)
			_, err = e.Process()
			if tc.wantErr == "" {
				assert.NilError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestKeySwitchOnAnOptionalBlock(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("things", DefineIter([]*Attribute{
			String("id", Required()),
			// optional: hangs off a `probe` block that need not be there
			String("probe", Path("probe", Either("http", "function")), Captures()),
			String(Key("probe", "http", "path")),
			String("lid", Path("lid", Either("screw")), Captures()),
			// mandatory: the switch is at the top level, so its parent is the document
			String("shape", Path(Either("round", "square")), Captures()),
		})),
	))

	type testCase struct{ name, doc, wantErr, wantProbe string }
	for _, tc := range []testCase{
		{"optional block absent", "id: one\nround: {}\n", "", ""},
		{"optional block present", "id: one\nround: {}\nprobe:\n    http:\n        path: /x\n", "", "http"},
		{"optional block present, unlisted key", "id: one\nround: {}\nprobe:\n    telepathy: {}\n", "unknown key 'telepathy'", ""},
		{"top-level switch, nothing matched", "id: one\n", "attribute shape has an empty key: write one of round or square", ""},
		{"optional block present, nothing matched", "id: one\nround: {}\nprobe: {}\n", "one.yaml:3:8: attribute probe has an empty key: write one of probe/http or probe/function", ""},
		{"a block with one branch, nothing matched", "id: one\nround: {}\nlid: {}\n", "one.yaml:3:6: attribute lid has an empty key: write lid/screw", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
			assert.NilError(t, fs.WriteFile("/things/one.yaml", []byte(tc.doc), 0o644))
			e, err := New(schema, yaseer.VirtualFS(fs, "/"))
			assert.NilError(t, err)
			obj, err := e.Process()
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			assert.NilError(t, err)
			things, err := obj.Child("things").Object()
			assert.NilError(t, err)
			thing, err := things.Child("one").Object()
			assert.NilError(t, err)
			got := thing.Get("probe")
			if tc.wantProbe == "" {
				assert.Assert(t, got == nil, "an absent block leaves the key unset, not empty; got %v", got)
				return
			}
			assert.Equal(t, got, tc.wantProbe)
		})
	}
}

func TestAGroupNamesItsOwnDocument(t *testing.T) {
	schema := SchemaDefinition(Root(
		Attributes(String("id")),
		DefineGroup("scopes",
			DefineIterGroup([]*Attribute{String("id", Required()), String("owner")},
				DefineGroup("things", DefineIter([]*Attribute{
					String("id", Required()),
				}, Nested(DefineGroup("config", DefineIter([]*Attribute{String("value")}))))),
			).With(Leaf("scope")),
		),
	))

	fs := fsys.NewMem()
	assert.NilError(t, fs.WriteFile("/config.yaml", []byte("id: root\n"), 0o644))
	// the scope's own fields live in scope.yaml, exactly as the DSL says
	assert.NilError(t, fs.WriteFile("/scopes/a/scope.yaml", []byte("id: a\nowner: me\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/scopes/a/things/t.yaml",
		[]byte("id: t\nconfig:\n    LOG_LEVEL:\n        value: info\n"), 0o644))

	e, err := New(schema, yaseer.VirtualFS(fs, "/"))
	assert.NilError(t, err)
	obj, err := e.Process()
	assert.NilError(t, err)

	scopes, err := obj.Child("scopes").Object()
	assert.NilError(t, err)
	a, err := scopes.Child("a").Object()
	assert.NilError(t, err)
	assert.Equal(t, a.Get("owner"), "me", "the scope read its own fields from scope.yaml")

	things, err := a.Child("things").Object()
	assert.NilError(t, err)
	tObj, err := things.Child("t").Object()
	assert.NilError(t, err)
	cfg, err := tObj.Child("config").Object()
	assert.NilError(t, err, "a nested group named config used to vanish")
	entry, err := cfg.Child("LOG_LEVEL").Object()
	assert.NilError(t, err)
	assert.Equal(t, entry.Get("value"), "info")
}
