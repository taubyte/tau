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
// This reads the imports of every Go file under services and fails on a crossing not
// listed below, on a listed one no longer there, and on one listed as a test's that
// code outside the tests has taken up. Each is debt, said for what it is, to be
// removed.
func TestNoServiceImportsAnotherButItsClient(t *testing.T) {
	found, err := findImports(filepath.Join("..", "services"), "services", serviceCrossing)
	if err != nil {
		t.Fatal(err)
	}
	held(t, found, crossings, testCrossings)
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
// make every service using it depend on that one.
func TestNoPkgImportsAService(t *testing.T) {
	found, err := findImports(filepath.Join("..", "pkg"), "pkg", func(from, _, pkg string) string {
		return "pkg/" + from + " -> " + pkg
	})
	if err != nil {
		t.Fatal(err)
	}
	held(t, found, nil, pkgTestCrossings)
}

// held fails on a crossing found and not listed, a listed one not found, and a test's
// that code outside the tests has taken up.
func held(t *testing.T, found map[string]imported, inCode, inTests map[string]string) {
	t.Helper()
	for key, at := range found {
		listed, why := inCode, inCode[key]
		if at.test {
			listed, why = inTests, inTests[key]
		}
		if _, ok := listed[key]; !ok {
			if at.test {
				t.Errorf("%s: %s: a test reaches another service only through its client or its double", at.file, key)
			} else {
				t.Errorf("%s: %s: a service reaches another only through that service's client package", at.file, key)
			}
		} else if why == "" {
			t.Errorf("%s is listed with no reason", key)
		}
	}
	for key := range inCode {
		if at, ok := found[key]; !ok {
			t.Errorf("crossings names %s, which is no longer there", key)
		} else if at.test {
			t.Errorf("crossings names %s, which only tests import now: list it with the tests'", key)
		}
	}
	for key := range inTests {
		if at, ok := found[key]; !ok || !at.test {
			t.Errorf("the tests' crossings name %s, which no test alone imports", key)
		}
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

// crossings is every import from one service into another that is not its client,
// and why it is there.
var crossings = map[string]string{
	"builder -> auth":                "client in its server package",
	"builder -> cm":                  "client in its server package",
	"dns -> worker/engine":           "a contract bit from its server package",
	"dns -> worker/placement":        "client in its server package",
	"forge -> auth":                  "client in its server package",
	"forge -> auth/orgs":             "a contract bit from its server package",
	"gateway -> worker/engine":       "a contract bit from its server package",
	"gateway -> worker/placement":    "client in its server package",
	"plm -> auth":                    "client in its server package",
	"plm -> auth/orgs":               "a contract bit from its server package",
	"plm -> cm":                      "client in its server package",
	"primitives -> worker/engine":    "client in its server package",
	"primitives -> worker/placement": "client in its server package",
	"proxy -> worker/placement":      "client in its server package",
	"worker -> plm/jobs":             "reads plm's job database",
}

// testCrossings is the same, imported only by tests.
var testCrossings = map[string]string{
	"auth -> keyring":        "a test reaches into it",
	"builder -> manifests":   "a test reaches into it",
	"cm -> keyring":          "a test reaches into it",
	"database -> manifests":  "a test reaches into it",
	"placement -> manifests": "a test reaches into it",
	"plm -> auth/projects":   "a test reaches into it",
	"plm -> keyring":         "a test reaches into it",
	"plm -> manifests":       "a test reaches into it",
	"plm -> storage":         "a test runs the real storage server",
	"proxy -> worker/engine": "a test reaches into it",
	"vault -> keyring":       "a test reaches into it",
	"worker -> keyring":      "a test reaches into it",
	"worker -> manifests":    "a test reaches into it",
	"worker -> primitives":   "a test runs the real primitives server",
	"worker -> storage":      "a test runs the real storage server",
	"worker -> vault":        "a test reaches into it",
}

// pkgTestCrossings is every service a pkg's tests import, and why.
var pkgTestCrossings = map[string]string{
	"pkg/secrets -> keyring": "a test runs the real keyring server",
}
