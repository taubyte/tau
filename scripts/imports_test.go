package scripts

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const servicesPath = "github.com/taubyte/tau/services/"

// A SERVICE IMPORTS NOTHING OF ANOTHER BUT ITS CLIENT. Services talk through clients:
// services/x imports from services/y only services/y/client, never y's server
// package, its internals, a name, an error or a type of it. A test may also import
// y's test double (services/y/mock, services/y/ytest).
//
// This reads the imports of every Go file under services and fails on any crossing.
// A test that needs y running runs it through y's double, on a node of its own.
func TestNoServiceImportsAnotherButItsClient(t *testing.T) {
	found, err := findImports(filepath.Join("..", "services"), "services", serviceCrossing)
	if err != nil {
		t.Fatal(err)
	}
	refused(t, found,
		"a service reaches another only through that service's client package",
		"a test reaches another service only through its client or its double")
}

// A CLIENT PACKAGE IS ITS SERVICE'S CONTRACT, never a door into the server: whoever
// imports services/y/client gets no part of y's server with it.
func TestNoClientImportsItsServer(t *testing.T) {
	found, err := findImports(filepath.Join("..", "services"), "services", func(from, fromSub, pkg string) string {
		to, sub, _ := strings.Cut(pkg, "/")
		if !client(fromSub) || to != from || client(sub) {
			return ""
		}
		return from + "/" + fromSub + " -> " + pkg
	})
	if err != nil {
		t.Fatal(err)
	}
	for key, at := range found {
		if !at.test {
			t.Errorf("%s: %s: a client package carries none of its server", at.file, key)
		}
	}
}

// PKG IS SHARED MECHANISM AND KNOWS NO SERVICE. A pkg that imported a service would
// make every service using it depend on that one, and a pkg's test that needed one
// would be a service's client living in pkg.
func TestNoPkgImportsAService(t *testing.T) {
	found, err := findImports(filepath.Join("..", "pkg"), "pkg", func(from, _, pkg string) string {
		return "pkg/" + from + " -> " + pkg
	})
	if err != nil {
		t.Fatal(err)
	}
	refused(t, found, "pkg imports no service", "a pkg's test reaches a service only through its double")
}

// refused fails on every crossing found, saying why for code's and for a test's.
func refused(t *testing.T, found map[string]imported, code, test string) {
	t.Helper()
	for key, at := range found {
		why := code
		if at.test {
			why = test
		}
		t.Errorf("%s: %s: %s", at.file, key, why)
	}
}

// imported is one crossing: a file it is in, and whether only tests have it.
type imported struct {
	file string
	test bool
}

// crossingOf names a crossing from package from/fromSub into services/pkg, or answers
// "" for an import that is none.
type crossingOf func(from, fromSub, pkg string) string

// serviceCrossing is an import from one service into another that is not its client.
func serviceCrossing(from, _, pkg string) string {
	to, sub, _ := strings.Cut(pkg, "/")
	if to == from || client(sub) {
		return ""
	}
	return from + " -> " + pkg
}

// findImports is every crossing under root, keyed by its name, with one file it is in
// and whether any file outside the tests has it. A test's import of a double is none.
func findImports(root, base string, crossing crossingOf) (map[string]imported, error) {
	found := map[string]imported{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		from, fromSub, _ := strings.Cut(filepath.Dir(rel), "/")
		if from == "." {
			from = ""
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		test := strings.HasSuffix(path, "_test.go")
		for _, spec := range f.Imports {
			imp, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			pkg, ok := strings.CutPrefix(imp, servicesPath)
			if !ok {
				continue
			}
			if _, sub, _ := strings.Cut(pkg, "/"); test && double(sub) {
				continue
			}
			key := crossing(from, fromSub, pkg)
			if key == "" {
				continue
			}
			at, seen := found[key]
			if !seen || at.test && !test {
				found[key] = imported{file: base + "/" + rel, test: test}
			}
		}
		return nil
	})
	return found, err
}

// client is whether a service's subpackage is its client, or inside it.
func client(sub string) bool { return sub == "client" || strings.HasPrefix(sub, "client/") }

// double is whether a service's subpackage is its test double.
func double(sub string) bool {
	last := sub[strings.LastIndex(sub, "/")+1:]
	return last == "mock" || strings.HasSuffix(last, "test")
}
