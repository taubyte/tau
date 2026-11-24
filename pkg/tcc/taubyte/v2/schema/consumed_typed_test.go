package schema_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Follows a consumer through pkg/specs' generated types (`specs.ReadGateway(r)`
// then `gw.Route.Path`). A named field is a key read, with the key taken off the
// generated key constants. A value is a generated type when a ReadX produced it, it was
// declared as one, or it was reached through one; not a type checker, but a
// missed read surfaces as an unread attribute.

// genField is one field of a generated type: a leaf at a key, or a nested type
// read under a prefix.
type genField struct {
	leaf   []string // the key a scalar is read at, relative to its reader's resource
	sub    string   // the generated type a block or an entry reads as
	prefix []string // what the nested reader is handed, relative to this one's
}

// genTypes is every generated struct and its fields, off pkg/specs/kinds.go.
type genTypes map[string]map[string]genField

var (
	generatedOnce sync.Once
	generated     genTypes
)

func generatedTypes(t *testing.T, root string) genTypes {
	generatedOnce.Do(func() {
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, "pkg/specs/kinds.go"), nil, 0)
		require.NoError(t, err)
		generated = readGenerated(file)
	})
	require.NotEmpty(t, generated, "pkg/specs/kinds.go declares no generated readers")
	return generated
}

// readGenerated takes each generated type's fields off its struct and the key
// each is read at off its `<Type>Key<Field>` constant. A block's keys are spelled
// from the reader it sits in; an entry's from the entry, which is read under its
// field's key.
func readGenerated(file *ast.File) genTypes {
	readers := map[string]bool{}
	keys := map[string]string{}
	structs := map[string]*ast.StructType{}
	for _, declared := range file.Decls {
		switch value := declared.(type) {
		case *ast.FuncDecl:
			if value.Recv == nil && strings.HasPrefix(value.Name.Name, "Read") {
				readers[strings.TrimPrefix(value.Name.Name, "Read")] = true
			}
		case *ast.GenDecl:
			for _, spec := range value.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					if st, ok := spec.Type.(*ast.StructType); ok {
						structs[spec.Name.Name] = st
					}
				case *ast.ValueSpec:
					for i, name := range spec.Names {
						if i < len(spec.Values) {
							if text, ok := stringLit(spec.Values[i]); ok {
								keys[name.Name] = text
							}
						}
					}
				}
			}
		}
	}

	out := genTypes{}
	for name, st := range structs {
		if !readers[name] {
			continue
		}
		fields := map[string]genField{}
		for _, field := range st.Fields.List {
			for _, fieldName := range field.Names {
				key, ok := keys[name+"Key"+fieldName.Name]
				if !ok {
					continue
				}
				path := strings.Split(key, "/")
				sub, many := generatedElem(field.Type, readers)
				switch {
				case sub == "":
					fields[fieldName.Name] = genField{leaf: path}
				case many:
					fields[fieldName.Name] = genField{sub: sub, prefix: append(path, "*")}
				default:
					fields[fieldName.Name] = genField{sub: sub}
				}
			}
		}
		out[name] = fields
	}
	return out
}

// generatedElem is the generated type a field holds, and whether it holds many.
func generatedElem(e ast.Expr, readers map[string]bool) (string, bool) {
	switch value := e.(type) {
	case *ast.Ident:
		if readers[value.Name] {
			return value.Name, false
		}
	case *ast.ArrayType:
		sub, _ := generatedElem(value.Elt, readers)
		return sub, sub != ""
	case *ast.MapType:
		sub, _ := generatedElem(value.Value, readers)
		return sub, sub != ""
	}
	return "", false
}

// bound is what a name or an expression is: a generated type, read under a
// prefix of the resource it came from.
type bound struct {
	typ    string
	prefix []string
}

// typedPackage is what a consumer's own package declares in generated types:
// struct fields and function results, so `c.gateway.Route` and `gatewayOf(r).Route`
// are followed into a file that never called a reader itself.
type typedPackage struct {
	fields  map[string]string
	results map[string]string
}

var (
	typedPackagesMu sync.Mutex
	typedPackages   = map[string]typedPackage{}
)

func typedPackageOf(dir string, types genTypes) typedPackage {
	typedPackagesMu.Lock()
	defer typedPackagesMu.Unlock()
	if held, ok := typedPackages[dir]; ok {
		return held
	}
	out := typedPackage{fields: map[string]string{}, results: map[string]string{}}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, entry.Name()), nil, parser.ParseComments)
		if err != nil || generatedHeader(file) {
			continue
		}
		alias := specsAlias(file)
		if alias == "" {
			continue
		}
		ast.Inspect(file, func(node ast.Node) bool {
			switch value := node.(type) {
			case *ast.StructType:
				for _, field := range value.Fields.List {
					if typ := typeName(field.Type, alias, types); typ != "" {
						for _, name := range field.Names {
							out.fields[name.Name] = typ
						}
					}
				}
			case *ast.FuncDecl:
				if value.Type.Results != nil && len(value.Type.Results.List) > 0 {
					if typ := typeName(value.Type.Results.List[0].Type, alias, types); typ != "" {
						out.results[value.Name.Name] = typ
					}
				}
			}
			return true
		})
	}
	typedPackages[dir] = out
	return out
}

// local is the alias of a file in pkg/specs itself, which names its own types and
// readers unqualified.
const local = "."

// specsAlias is the name a file imports pkg/specs under, local for a file of
// pkg/specs, or "" when it does neither.
func specsAlias(file *ast.File) string {
	if file.Name.Name == "specs" {
		return local
	}
	for _, imported := range file.Imports {
		if imported.Path.Value != specsImportPath {
			continue
		}
		if imported.Name != nil {
			return imported.Name.Name
		}
		return "specs"
	}
	return ""
}

// typeName is the generated type a declared type holds, one or many of: a
// collection of entries is read the way one entry is.
func typeName(e ast.Expr, alias string, types genTypes) string {
	switch value := e.(type) {
	case *ast.Ident:
		if _, ok := types[value.Name]; ok && alias == local {
			return value.Name
		}
	case *ast.SelectorExpr:
		if pkg, ok := value.X.(*ast.Ident); ok && pkg.Name == alias {
			if _, ok := types[value.Sel.Name]; ok {
				return value.Sel.Name
			}
		}
	case *ast.StarExpr:
		return typeName(value.X, alias, types)
	case *ast.ArrayType:
		return typeName(value.Elt, alias, types)
	case *ast.MapType:
		return typeName(value.Value, alias, types)
	case *ast.Ellipsis:
		return typeName(value.Elt, alias, types)
	}
	return ""
}

// typedReadsIn is every key one file reads through a generated type, as the
// patterns readsIn produces for a spelled read.
func typedReadsIn(file *ast.File, pkg typedPackage, types genTypes) map[string]bool {
	out := map[string]bool{}
	alias := specsAlias(file)
	if alias == "" {
		return out
	}

	for _, declared := range file.Decls {
		function, ok := declared.(*ast.FuncDecl)
		if !ok || function.Body == nil {
			continue
		}
		env := map[string]bound{}
		params := func(list *ast.FieldList) {
			if list == nil {
				return
			}
			for _, field := range list.List {
				if typ := typeName(field.Type, alias, types); typ != "" {
					for _, name := range field.Names {
						env[name.Name] = bound{typ: typ}
					}
				}
			}
		}
		params(function.Type.Params)

		var typeOf func(e ast.Expr) (bound, bool)
		typeOf = func(e ast.Expr) (bound, bool) {
			switch value := e.(type) {
			case *ast.Ident:
				held, ok := env[value.Name]
				return held, ok
			case *ast.ParenExpr:
				return typeOf(value.X)
			case *ast.StarExpr:
				return typeOf(value.X)
			case *ast.UnaryExpr:
				return typeOf(value.X)
			case *ast.IndexExpr:
				return typeOf(value.X)
			case *ast.CallExpr:
				switch fun := value.Fun.(type) {
				case *ast.SelectorExpr:
					if pkgName, ok := fun.X.(*ast.Ident); ok && pkgName.Name == alias && strings.HasPrefix(fun.Sel.Name, "Read") {
						if _, ok := types[strings.TrimPrefix(fun.Sel.Name, "Read")]; ok {
							return bound{typ: strings.TrimPrefix(fun.Sel.Name, "Read")}, true
						}
					}
					if typ, ok := pkg.results[fun.Sel.Name]; ok {
						return bound{typ: typ}, true
					}
				case *ast.Ident:
					if typ := strings.TrimPrefix(fun.Name, "Read"); alias == local && typ != fun.Name {
						if _, ok := types[typ]; ok {
							return bound{typ: typ}, true
						}
					}
					if typ, ok := pkg.results[fun.Name]; ok {
						return bound{typ: typ}, true
					}
				}
			case *ast.SelectorExpr:
				if outer, ok := typeOf(value.X); ok {
					if field, ok := types[outer.typ][value.Sel.Name]; ok && field.sub != "" {
						return bound{typ: field.sub, prefix: append(append([]string{}, outer.prefix...), field.prefix...)}, true
					}
					return bound{}, false
				}
				if typ, ok := pkg.fields[value.Sel.Name]; ok {
					return bound{typ: typ}, true
				}
			}
			return bound{}, false
		}

		bind := func(target ast.Expr, value ast.Expr) {
			name, ok := target.(*ast.Ident)
			if !ok || name.Name == "_" {
				return
			}
			if held, ok := typeOf(value); ok {
				env[name.Name] = held
			}
		}

		// Twice, so a name bound after a closure that reads it is still known.
		for round := 0; round < 2; round++ {
			ast.Inspect(function.Body, func(node ast.Node) bool {
				switch value := node.(type) {
				case *ast.FuncLit:
					params(value.Type.Params)
				case *ast.AssignStmt:
					if len(value.Lhs) == len(value.Rhs) {
						for i := range value.Lhs {
							bind(value.Lhs[i], value.Rhs[i])
						}
					} else if len(value.Rhs) == 1 {
						bind(value.Lhs[0], value.Rhs[0])
					}
				case *ast.ValueSpec:
					if typ := typeName(value.Type, alias, types); typ != "" {
						for _, name := range value.Names {
							env[name.Name] = bound{typ: typ}
						}
					}
					for i := range value.Values {
						if i < len(value.Names) {
							bind(value.Names[i], value.Values[i])
						}
					}
				case *ast.RangeStmt:
					if value.Value != nil {
						bind(value.Value, value.X)
					}
				}
				return true
			})
		}

		ast.Inspect(function.Body, func(node ast.Node) bool {
			selector, ok := node.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			outer, ok := typeOf(selector.X)
			if !ok {
				return true
			}
			// A PRESENCE TEST IS NOT A VALUE, here as in the generated reader:
			// Declared says a block was written and reads none of its fields.
			if field, ok := types[outer.typ][selector.Sel.Name]; ok && field.leaf != nil {
				out[strings.Join(append(append([]string{}, outer.prefix...), field.leaf...), "/")] = true
			}
			return true
		})
	}
	return out
}

// absoluteKeys is every compiled key a kind's generated reader decodes, as a
// pattern from the resource: what a spelled read is measured against.
func absoluteKeys(types genTypes, typ string, prefix []string, depth int, out map[string]bool) {
	if depth > 8 {
		return
	}
	for _, field := range types[typ] {
		if field.leaf != nil {
			out[strings.Join(append(append([]string{}, prefix...), field.leaf...), "/")] = true
			continue
		}
		absoluteKeys(types, field.sub, append(append([]string{}, prefix...), field.prefix...), depth+1, out)
	}
}
