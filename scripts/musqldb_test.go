package scripts

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A SERVICE KEEPS ONE MUSQL DATABASE. Its tables, whatever tcc or the service
// declares, all live in it, opened through pkg/raftsql. A second database splits
// what one transaction should cover; a database opened past raftsql has no group
// deciding who writes.
//
// This reads every service package and fails on a second raftsql.Open, and on any
// open of musql's own, which is raftsql's to make, but where projects' databases are
// opened.
func TestAServiceKeepsOneMusqlDatabase(t *testing.T) {
	opens := map[string][]string{}
	served := map[string]bool{}
	err := filepath.WalkDir("../services", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return err
			}
			name := p[strings.LastIndex(p, "/")+1:]
			if imp.Name != nil {
				name = imp.Name.Name
			}
			names[name] = p
		}
		rel := strings.TrimPrefix(filepath.ToSlash(path), "../")
		svc := strings.SplitN(rel, "/", 3)[1]
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			switch p, fn := names[pkg.Name], sel.Sel.Name; {
			case p == "github.com/taubyte/tau/pkg/raftsql" && fn == "Open":
				opens[svc] = append(opens[svc], rel)
			case strings.HasPrefix(p, "github.com/samyfodil/musql/") && strings.HasPrefix(fn, "Open"),
				p == "github.com/samyfodil/musql/boost" && fn == "Wrap":
				if _, ok := projects[rel]; ok {
					served[rel] = true
					break
				}
				t.Errorf("%s: %s.%s opens a musql database past pkg/raftsql", rel, pkg.Name, fn)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) == 0 {
		t.Fatal("no service opens a database through raftsql: the scan found nothing to check")
	}
	for svc, at := range opens {
		if len(at) > 1 {
			t.Errorf("services/%s opens %d musql databases (%s): a service keeps one, its tables all in it", svc, len(at), strings.Join(at, ", "))
		}
	}
	for rel := range projects {
		if !served[rel] {
			t.Errorf("projects names %s, which no longer opens a musql database", rel)
		}
	}
}

// projects is each file that opens projects' databases rather than its service's own,
// and why that is not raftsql's.
var projects = map[string]string{
	"services/database/engines/sql/distributed/distributed.go": "a project's sql database is its own musql database, replicated among its copies by crdt, which is the database service's to serve",
}
