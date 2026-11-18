//go:build js && wasm

package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall/js"
	"testing"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/wasm/result"
)

// fixture is the basic project as the explorer hands it over: { path: contents }.
func fixture(tb testing.TB) js.Value {
	root := "../fixtures/basic"
	files := js.Global().Get("Object").New()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files.Set(filepath.ToSlash(rel), string(body))
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	return files
}

func options(regions any) js.Value {
	o := js.Global().Get("Object").New()
	o.Set("branch", "main")
	if regions != nil {
		o.Set("regions", regions)
	}
	return o
}

func TestCompile(t *testing.T) {
	files := fixture(t)
	for _, regions := range []any{nil, "named", []any{"eu"}} {
		out := compileFn(js.Undefined(), []js.Value{files, options(regions)}).(js.Value)
		if e := out.Get("error"); !e.IsUndefined() {
			t.Fatalf("regions %v: %s", regions, e.String())
		}
		for _, key := range []string{"object", "findings", "views", "names", "resources", "scopes", "relations", "lowered", "loweredFiles", "validations"} {
			if out.Get(key).IsUndefined() {
				t.Fatalf("regions %v: no %s", regions, key)
			}
		}
	}
}

// BenchmarkCompile is the explorer's keystroke, exactly: compile(files, { branch: "main" }).
func BenchmarkCompile(b *testing.B) {
	files, opts := fixture(b), options(nil)
	b.ReportAllocs()
	for b.Loop() {
		compileFn(js.Undefined(), []js.Value{files, opts})
	}
}

// BenchmarkToJS is the part of a keystroke that carries the answer across to JS.
func BenchmarkToJS(b *testing.B) {
	fs, err := sourceFs(fixture(b))
	if err != nil {
		b.Fatal(err)
	}
	out, err := result.Compile(fs, "main", schema.UnissuedProject, result.NoRegions{})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		toJS(out)
	}
}
