package schema_test

import (
	"go/parser"
	"go/scanner"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

func TestV2ImportsNoneOfV1sAddressSpace(t *testing.T) {
	const (
		v1specs  = "github.com/taubyte/tau/legacy/specs"
		v1schema = "github.com/taubyte/tau/legacy/schema"
	)
	root, err := filepath.Abs("..")
	assert.NilError(t, err)

	fset := token.NewFileSet()
	var found []string
	assert.NilError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			return perr
		}
		rel, _ := filepath.Rel(root, path)
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if p == v1specs || strings.HasPrefix(p, v1specs+"/") ||
				p == v1schema || strings.HasPrefix(p, v1schema+"/") {
				found = append(found, rel+" imports "+p)
			}
		}
		return nil
	}))

	assert.DeepEqual(t, found, []string(nil))
}

// projectWord is v2's name for the root, in any case and either number.
var projectWord = regexp.MustCompile(`(?i)\bprojects?\b`)

// TestTccsGenericLayerSpeaksNoneOfV2sWords holds tcc's generic packages to the rule
// that they serve every vocabulary: no v2 kind is spelled as a string there, and the
// root is never called by v2's name for it — in code, strings or comments.
func TestTccsGenericLayerSpeaksNoneOfV2sWords(t *testing.T) {
	kinds := map[string]bool{}
	for _, root := range [][]*engine.Node{schema.GenerationRoot(), schema.KindRoot()} {
		for name := range engine.Kinds(root) {
			kinds[name] = true
		}
	}
	assert.Assert(t, len(kinds) > 0)

	var found []string
	for _, dir := range []string{"engine", "interp", "object", "transform", "session"} {
		root, err := filepath.Abs(filepath.Join("..", "..", "..", dir))
		assert.NilError(t, err)
		assert.NilError(t, filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(filepath.Join(root, ".."), path)
			found = append(found, v2WordsIn(rel, src, kinds)...)
			return nil
		}))
	}

	assert.DeepEqual(t, found, []string(nil))
}

func v2WordsIn(name string, src []byte, kinds map[string]bool) []string {
	// an import path is Go's, not the vocabulary's: "sync" is a package there
	imports := map[int]bool{}
	if f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly); err == nil {
		for _, imp := range f.Imports {
			imports[int(imp.Path.Pos())-1] = true
		}
	}

	fset := token.NewFileSet()
	file := fset.AddFile(name, -1, len(src))
	var s scanner.Scanner
	s.Init(file, src, nil, scanner.ScanComments)

	var out []string
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			return out
		}
		at := fset.Position(pos).String()
		switch tok {
		case token.COMMENT:
			if projectWord.MatchString(lit) {
				out = append(out, at+": comment names the root "+projectWord.FindString(lit))
			}
		case token.STRING:
			v, err := strconv.Unquote(lit)
			if err != nil || imports[file.Offset(pos)] {
				continue
			}
			if kinds[v] {
				out = append(out, at+": spells the v2 kind "+lit)
			}
			if projectWord.MatchString(v) {
				out = append(out, at+": a string names the root "+projectWord.FindString(v))
			}
		case token.IDENT:
			for _, word := range camelWords(lit) {
				if projectWord.MatchString(word) {
					out = append(out, at+": identifier "+lit)
					break
				}
			}
		}
	}
}

// camelWords splits an identifier into its words: loweredProject is lowered, Project.
func camelWords(ident string) []string {
	var out []string
	start := 0
	for i, r := range ident {
		if i > start && (unicode.IsUpper(r) || r == '_') {
			out = append(out, strings.Trim(ident[start:i], "_"))
			start = i
		}
	}
	return append(out, strings.Trim(ident[start:], "_"))
}
