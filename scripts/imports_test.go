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
// listed below, and on a listed one no longer there. Each is debt, said for what it
// is, to be removed.
func TestNoServiceImportsAnotherButItsClient(t *testing.T) {
	found, err := findCrossings(filepath.Join("..", "services"))
	if err != nil {
		t.Fatal(err)
	}
	for key, at := range found {
		if why, ok := crossings[key]; !ok {
			t.Errorf("%s: %s: a service reaches another only through that service's client package", at, key)
		} else if why == "" {
			t.Errorf("%s is listed with no reason", key)
		}
	}
	for key := range crossings {
		if _, ok := found[key]; !ok {
			t.Errorf("crossings names %s, which is no longer there", key)
		}
	}
}

// findCrossings is every import from one service into another that is not its
// client, keyed "x -> y/pkg", with one file it is in.
func findCrossings(root string) (map[string]string, error) {
	found := map[string]string{}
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
		from, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		test := strings.HasSuffix(path, "_test.go")
		for _, spec := range f.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			pkg, ok := strings.CutPrefix(imported, servicesPath)
			if !ok {
				continue
			}
			to, sub, _ := strings.Cut(pkg, "/")
			if to == from || sub == "client" || test && double(sub) {
				continue
			}
			key := from + " -> " + pkg
			if _, ok := found[key]; !ok {
				found[key] = filepath.ToSlash(filepath.Join("services", rel))
			}
		}
		return nil
	})
	return found, err
}

// double is whether a service's subpackage is its test double.
func double(sub string) bool {
	last := sub[strings.LastIndex(sub, "/")+1:]
	return last == "mock" || strings.HasSuffix(last, "test")
}

// crossings is every import from one service into another that is not its client,
// and why it is there.
var crossings = map[string]string{
	"auth -> cm":                      "client in its server package",
	"auth -> cm/settings":             "client in its server package",
	"auth -> forge/client/drivers":    "runs forge's git-host drivers",
	"builder -> auth":                 "client in its server package",
	"builder -> cm":                   "client in its server package",
	"builder -> forge/client/drivers": "runs forge's git-host drivers",
	"builder -> manifests":            "client in its server package",
	"builder -> plm/artifact":         "runs plm's code",
	"builder -> plm/deploy":           "runs plm's code",
	"builder -> plm/descriptor":       "its own descriptor lives in plm",
	"builder -> plm/joblog":           "runs plm's code",
	"builder -> plm/linked":           "runs plm's code",
	"builder -> plm/livelog":          "runs plm's code",
	"builder -> plm/run":              "runs plm's code",
	"builder -> plm/uploads":          "runs plm's code",
	"builder -> storage":              "client in its server package",
	"builder -> vault":                "client in its server package",
	"database -> cm/settings":         "client in its server package",
	"database -> manifests":           "client in its server package",
	"database -> vault":               "client in its server package",
	"dns -> cm":                       "client in its server package",
	"dns -> gateway":                  "a contract bit from its server package",
	"dns -> manifests":                "client in its server package",
	"dns -> placement":                "client in its server package",
	"dns -> proxy":                    "a contract bit from its server package",
	"dns -> worker/engine":            "a contract bit from its server package",
	"dns -> worker/placement":         "client in its server package",
	"forge -> auth":                   "client in its server package",
	"forge -> auth/orgs":              "a contract bit from its server package",
	"forge -> cm":                     "client in its server package",
	"forge -> plm/clients":            "client in its server package",
	"forge -> plm/descriptor":         "a contract bit from its server package",
	"gateway -> cm":                   "client in its server package",
	"gateway -> manifests":            "client in its server package",
	"gateway -> placement":            "client in its server package",
	"gateway -> worker/engine":        "a contract bit from its server package",
	"gateway -> worker/placement":     "client in its server package",
	"manifests -> cm/settings":        "client in its server package",
	"placement -> cm/settings":        "client in its server package",
	"placement -> manifests":          "client in its server package",
	"plm -> auth":                     "client in its server package",
	"plm -> auth/orgs":                "a contract bit from its server package",
	"plm -> cm":                       "client in its server package",
	"plm -> cm/settings":              "client in its server package",
	"plm -> manifests":                "client in its server package",
	"plm -> storage":                  "client in its server package",
	"plm -> vault":                    "client in its server package",
	"primitives -> cm/settings":       "client in its server package",
	"primitives -> manifests":         "client in its server package",
	"primitives -> placement":         "client in its server package",
	"primitives -> worker/engine":     "client in its server package",
	"primitives -> worker/placement":  "client in its server package",
	"proxy -> manifests":              "client in its server package",
	"proxy -> placement":              "client in its server package",
	"proxy -> worker/placement":       "client in its server package",
	"storage -> cm/settings":          "client in its server package",
	"vault -> cm/settings":            "client in its server package",
	"worker -> cm/settings":           "client in its server package",
	"worker -> database":              "client in its server package",
	"worker -> gateway":               "a contract bit from its server package",
	"worker -> manifests":             "client in its server package",
	"worker -> placement":             "client in its server package",
	"worker -> plm/jobs":              "reads plm's job database",
	"worker -> primitives":            "client in its server package",
	"worker -> storage":               "client in its server package",
	"worker -> vault":                 "client in its server package",

	// Only in tests.
	"auth -> keyring":          "a test reaches into it",
	"auth -> plm/clients":      "a test reaches into it",
	"builder -> plm/clients":   "a test reaches into it",
	"cm -> keyring":            "a test reaches into it",
	"forge -> plm/deploy":      "a test reaches into it",
	"gateway -> cm/settings":   "a test reaches into it",
	"plm -> auth/projects":     "a test reaches into it",
	"plm -> builder":           "a test reaches into it",
	"plm -> forge/client/fake": "a test reaches into it",
	"plm -> keyring":           "a test reaches into it",
	"proxy -> worker/engine":   "a test reaches into it",
	"vault -> keyring":         "a test reaches into it",
	"worker -> keyring":        "a test reaches into it",
}
