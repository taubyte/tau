// Package gen projects the tcc schema DSL (pkg/tcc/taubyte/v2/schema) into the
// files the rest of the tree reads it through: the JSON Schema, the explorer's
// TypeScript, and the typed readers under pkg/specs. It writes them to an output
// dir and can report which on-disk copies have drifted.
package gen

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	engine "github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The files this tool generates, by repo-relative path.
const (
	tsGenPath      = "pkg/tcc/taubyte/v2/explorer/src/gen/schema.ts"
	jsonSchemaPath = "pkg/tcc/taubyte/v2/config.schema.json"

	// clientTSPath is the same TypeScript, committed again in @taubyte/tcc,
	// which publishes it to authors. A second copy is a second file to drift.
	clientTSPath = "pkg/tcc/clients/js/src/gen/schema.ts"

	// readersPath is the typed view of every kind as it sits in a compiled object,
	// generated so its paths are the vocabulary's. Not under pkg/tcc/taubyte/v2, where
	// the vocabulary is defined, so generated and defining code stay distinguishable.
	readersPath = "pkg/specs/kinds.go"
	corePath    = "pkg/specs/project.go"
	// readerTestsPath is the readers' tests, generated with them.
	readerTestsPath = "pkg/specs/kinds_test.go"
	readersPkg      = "specs"
)

// v2Wire is where v2's compiled object is generated to.
var v2Wire = Wire{
	Proto:         "pkg/proto/tau/project/v1/project.proto",
	Package:       "tau.project.v1",
	GoImport:      "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1",
	Mapper:        "pkg/specs/mapped.go",
	MapperPackage: readersPkg,
	MapperTests:   "pkg/specs/mapped_test.go",
	Kernel:        "pkg/specs/checked.go",
	KernelTests:   "pkg/specs/checked_test.go",
}

// Generate returns repo-relative path -> content for the TypeScript schema, the JSON
// schema, the specs readers, and the compiled object's proto and mapper.
func Generate(root []*engine.Node) (map[string][]byte, error) {
	out := make(map[string][]byte, 2)
	ts, err := GenerateTS(schema.CompileRoot())
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(tsGenPath)] = ts
	out[filepath.FromSlash(clientTSPath)] = ts
	js, err := schema.JSONSchema()
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(jsonSchemaPath)] = js

	var kinds []string
	for name := range engine.Kinds(root) {
		kinds = append(kinds, name)
	}
	// THE LOWERED SHAPE is what a compile outputs: a lowering turns a resource
	// into a scope of resources of its own.
	lowered := interp.LoweredRoot(schema.CompileRoot())
	readers, err := RenderReaders(readersPkg, root, kinds, lowered)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(readersPath)] = readers
	tests, err := RenderReaderTests(readersPkg, root, kinds, lowered)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(readerTestsPath)] = tests

	core, err := RenderCore(readersPkg)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(corePath)] = core

	proto, err := RenderProto(lowered, v2Wire)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(v2Wire.Proto)] = proto
	mapper, err := RenderMapper(lowered, v2Wire)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(v2Wire.Mapper)] = mapper
	mapperTests, err := RenderMapperTests(lowered, v2Wire)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(v2Wire.MapperTests)] = mapperTests
	kernel, err := RenderKernel(lowered, v2Wire)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(v2Wire.Kernel)] = kernel
	kernelTests, err := RenderKernelTests(lowered, v2Wire)
	if err != nil {
		return nil, err
	}
	out[filepath.FromSlash(v2Wire.KernelTests)] = kernelTests
	return out, nil
}

// WriteTo writes the generated files under dir, mirroring the repo layout.
func WriteTo(dir string, gen map[string][]byte) error {
	for rel, b := range gen {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, b, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// Check reports which generated files on disk differ from what the vocabulary now
// produces, by repo-relative path.
func Check(repoRoot string, gen map[string][]byte) ([]string, error) {
	var drifted []string
	for rel, b := range gen {
		realBytes, err := os.ReadFile(filepath.Join(repoRoot, rel))
		if err != nil {
			if os.IsNotExist(err) {
				drifted = append(drifted, rel)
				continue
			}
			return nil, err
		}
		if !bytes.Equal(b, realBytes) {
			drifted = append(drifted, rel)
		}
	}
	sort.Strings(drifted)
	return drifted, nil
}

// PrintReport prints a per-file OK / drift summary.
func PrintReport(w io.Writer, gen map[string][]byte, drifted []string) {
	drift := make(map[string]bool, len(drifted))
	for _, rel := range drifted {
		drift[rel] = true
	}
	rels := make([]string, 0, len(gen))
	for rel := range gen {
		rels = append(rels, rel)
	}
	sort.Strings(rels)

	for _, rel := range rels {
		if !drift[rel] {
			fmt.Fprintf(w, "OK    %s\n", rel)
			continue
		}
		fmt.Fprintf(w, "DIFF  %s\n", rel)
		fmt.Fprintf(w, "        ! regenerated output differs (run tcc-gen and adopt)\n")
	}
	fmt.Fprintf(w, "\n%d generated files checked, %d with differences\n", len(rels), len(drifted))
}
