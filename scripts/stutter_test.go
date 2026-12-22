package scripts

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"
)

// NO NAME REPEATS ITS PACKAGE. A caller reads an exported name as pkg.Name, so a
// word of the package's name inside it says the same thing twice: worker.NewWorkers,
// containers.ContainerOption, raft.RaftStoragePrefix. A client package is read as
// the service it reaches (cm.New for services/cm/client), so its names repeat
// neither "client" nor the service's name. A name that is the package's name alone
// is the package's one thing (context.Context, cm.Client) and is not a repeat.
//
// What this reads is syntax: every exported top-level name of a package that is not
// main, split into its words, a plural read as its singular. A name whose word is
// another thing's own name says why in unrepeated.
func TestNoNameRepeatsItsPackage(t *testing.T) {
	found, err := findRepeats("..")
	if err != nil {
		t.Fatal(err)
	}
	for key, at := range found {
		if why, ok := unrepeated[key]; ok {
			if why == "" {
				t.Errorf("%s is allowed with no reason", key)
			}
			continue
		}
		t.Errorf("%s: %s repeats its package's name", at, key)
	}
	for key := range unrepeated {
		if _, ok := found[key]; !ok {
			t.Errorf("unrepeated names %s, which no longer repeats its package", key)
		}
	}
}

// unrepeated is each name that has a word of its package's name in it as another
// thing's own name, and what that thing is.
var unrepeated = map[string]string{
	"services/database/engines/sql.MySQL": "MySQL is the engine's name",
	"services/auth.OAuthSecretName":       "OAuth is the protocol's name",
}

func TestTheRepeatGuardReadsNamesAsWords(t *testing.T) {
	for name, want := range map[string][]string{
		"NewWorkers":        {"New", "Workers"},
		"RaftStoragePrefix": {"Raft", "Storage", "Prefix"},
		"JSONSchema":        {"JSON", "Schema"},
		"ServeSSH":          {"Serve", "SSH"},
		"ErrNotADatabase":   {"Err", "Not", "A", "Database"},
		"Client":            {"Client"},
	} {
		if got := words(name); strings.Join(got, " ") != strings.Join(want, " ") {
			t.Errorf("%s is %q, not %q", name, got, want)
		}
	}
	for _, c := range []struct {
		name    string
		against []string
		repeats bool
	}{
		{"NewWorkers", []string{"worker"}, true},
		{"DefaultDatabases", []string{"database"}, true},
		{"ErrNoIdentities", []string{"identity"}, true},
		{"ClientOn", []string{"client", "cm"}, true},
		{"Client", []string{"client", "cm"}, false},
		{"Workers", []string{"worker"}, false},
		{"StoragePrefix", []string{"raft"}, false},
		{"GenerateJSONSchema", []string{"jsonschema"}, true},
		{"JSONSchemaOptions", []string{"jsonschema"}, true},
		{"JSONSchema", []string{"jsonschema"}, false},
		{"JSON", []string{"schema"}, false},
	} {
		if got := repeats(c.name, c.against); got != c.repeats {
			t.Errorf("%s against %v repeats: %v, not %v", c.name, c.against, got, c.repeats)
		}
	}
}

// findRepeats is every exported top-level name under root repeating its package,
// keyed by its package's directory and name, with the file it is declared in.
func findRepeats(root string) (map[string]string, error) {
	found := map[string]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if rel != "." && skipped(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		if ast.IsGenerated(f) || f.Name.Name == "main" {
			return nil
		}
		dir := filepath.ToSlash(filepath.Dir(rel))
		against := readAs(dir, f.Name.Name)
		for _, name := range exported(f) {
			if repeats(name, against) {
				found[dir+"."+name] = filepath.ToSlash(rel)
			}
		}
		return nil
	})
	return found, err
}

// readAs is the names a package in dir is read as: its own, and for a service's
// client the service's.
func readAs(dir, pkg string) []string {
	against := []string{singular(pkg)}
	if parts := strings.Split(dir, "/"); len(parts) == 3 && parts[0] == "services" && parts[2] == "client" {
		against = append(against, singular(parts[1]))
	}
	return against
}

// exported is every exported name f declares at its top level, methods left out:
// a method is read off its value, not its package.
func exported(f *ast.File) []string {
	var out []string
	add := func(id *ast.Ident) {
		if id.IsExported() {
			out = append(out, id.Name)
		}
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				add(d.Name)
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					add(s.Name)
				case *ast.ValueSpec:
					for _, n := range s.Names {
						add(n)
					}
				}
			}
		}
	}
	return out
}

// repeats is whether a word of name, or a run of its words, spells one of against:
// a package called jsonschema is repeated by JSONSchemaOptions. The whole name is
// never a repeat, being the package's one thing.
func repeats(name string, against []string) bool {
	ws := words(name)
	for i := range ws {
		run := ""
		for j := i; j < len(ws); j++ {
			run += strings.ToLower(ws[j])
			if i == 0 && j == len(ws)-1 {
				continue
			}
			if slices.Contains(against, singular(run)) {
				return true
			}
		}
	}
	return false
}

// words is a mixed-caps name split where a word begins: an upper case letter after a
// lower case one, or the last capital of a run followed by lower case (JSONSchema is
// JSON and Schema).
func words(name string) []string {
	var out []string
	r := []rune(name)
	start := 0
	for i := 1; i < len(r); i++ {
		if !unicode.IsUpper(r[i]) {
			continue
		}
		if !unicode.IsUpper(r[i-1]) || (i+1 < len(r) && unicode.IsLower(r[i+1])) {
			out = append(out, string(r[start:i]))
			start = i
		}
	}
	return append(out, string(r[start:]))
}

// singular is w in lower case, a plural read as its singular.
func singular(w string) string {
	w = strings.ToLower(w)
	switch {
	case strings.HasSuffix(w, "ies") && len(w) > 3:
		return strings.TrimSuffix(w, "ies") + "y"
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) > 1:
		return strings.TrimSuffix(w, "s")
	}
	return w
}
