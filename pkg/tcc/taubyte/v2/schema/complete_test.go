package schema_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gopkg.in/yaml.v3"
	"gotest.tools/v3/assert"
)

func scoped(t *testing.T) *schema.Session {
	t.Helper()
	s, err := schema.NewSession(scopedFS(t), "/")
	assert.NilError(t, err)
	return s
}

func scopedFS(t *testing.T) fsys.FS {
	t.Helper()
	fs := fsys.NewMem()
	for p, c := range map[string]string{
		"/project.yaml":                                   "name: shop-app\n",
		"/package/paylib.yaml":                            "id: 7c2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/namespace/shop/meta.yaml":                       "id: 6b2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/namespace/shop/package/shoplib.yaml":            "id: 5a2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/namespace/shop/function/tier-check.yaml":        "package: shoplib\n",
		"/namespace/shop/namespace/eu/meta.yaml":          "id: 4a2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/namespace/shop/namespace/eu/function/vat.yaml":  "package: /shop/shoplib\n",
		"/function/checkout.yaml":                         "package: paylib\nauthorizer: /shop/tier-check\n",
		"/namespace/shop/namespace/eu/service/rates.yaml": "package: /shop/shoplib\n",
		"/proxy/edge.yaml":                                "forward:\n  service:\n    name: /shop/eu/rates\n",
		"/database/orders.yaml":                           "id: 1a2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/database/ledger.yaml":                           "id: 2a2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
		"/namespace/shop/database/carts.yaml":             "id: 3a2f1b0e-1d1a-4f5e-9d0b-0a1b2c3d4e5f\n",
	} {
		assert.NilError(t, fs.WriteFile(p, []byte(c), 0o644))
	}
	return fs
}

func TestCompleteNamesWhatAReferenceReaches(t *testing.T) {
	s := scoped(t)
	fn := []string{"function", "checkout"}
	vat := []string{"namespace", "shop", "namespace", "eu", "function", "vat"}

	got, err := s.Complete(fn, []string{"package"}, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"paylib", "shop/"})

	got, err = s.Complete(vat, []string{"package"}, "/shop/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"/shop/shoplib", "/shop/eu/"})
	assert.ErrorContains(t, s.ValidateField(vat, []string{"package"}, "paylib"), `no package named "paylib"`)

	got, err = s.Complete(fn, []string{"authorizer"}, "shop/t")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"shop/tier-check"})

	got, err = s.Complete([]string{"proxy", "edge"}, []string{"forward", "service", "name"}, "/shop/eu/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"/shop/eu/rates"})
	_, err = s.Complete([]string{"proxy", "edge"}, []string{"forward", "function", "name"}, "")
	assert.ErrorContains(t, err, "unknown field", "a branch the switch does not have")

	got, err = s.Complete(fn, []string{"execution", "call"}, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{})

	got, err = s.Complete([]string{"gateway", "g"}, []string{"cors", "methods"}, "PO")
	assert.NilError(t, err)
	assert.Assert(t, len(got) > 0, "an enum's members are its candidates")
	for _, m := range got {
		assert.Assert(t, strings.HasPrefix(m, "PO"), m)
	}

	_, err = s.Complete(fn, []string{"executon"}, "")
	assert.ErrorContains(t, err, "unknown field")
}

// The reference pickers sit inside entries: an access entry's key and its `name`, and a
// route's handler, one element of a list.
func TestCompleteReachesIntoEntries(t *testing.T) {
	s := scoped(t)
	fn := []string{"function", "checkout"}
	assert.NilError(t, s.Set(fn, []string{"database"}, map[string]any{"orders": map[string]any{"ops": []any{"get"}}}))

	got, err := s.Complete(fn, []string{"database"}, "")
	assert.NilError(t, err)
	// a new entry's key: a name in this scope, and not one already written
	assert.DeepEqual(t, got, []string{"ledger"})
	got, err = s.Complete(fn, []string{"database", "orders"}, "")
	assert.NilError(t, err)
	// an entry's own key: what it is, or another name not written
	assert.DeepEqual(t, got, []string{"ledger", "orders"})

	got, err = s.Complete(fn, []string{"database", "orders", "name"}, "shop/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"shop/carts", "shop/eu/"})
	assert.ErrorContains(t, s.ValidateField(fn, []string{"database", "orders", "name"}, "nowhere"), `no database named "nowhere"`)
	assert.NilError(t, s.ValidateField(fn, []string{"database", "orders", "name"}, "/shop/carts"))

	_, err = s.Complete(fn, []string{"database", "orders", "ops"}, "")
	assert.NilError(t, err)
	_, err = s.Complete(fn, []string{"database", "orders", "typo"}, "")
	assert.ErrorContains(t, err, "unknown field")
	_, err = s.Complete(fn, []string{"databse"}, "")
	assert.ErrorContains(t, err, "unknown field")

	gw := []string{"gateway", "g"}
	got, err = s.Complete(gw, []string{"routes", "0", "handler", "function", "name"}, "")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"checkout", "shop/"})
	got, err = s.Complete(gw, []string{"routes", "3", "handler", "service", "name"}, "/shop/eu/")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"/shop/eu/rates"})
	_, err = s.Complete(gw, []string{"routes", "first", "handler", "function", "name"}, "")
	assert.ErrorContains(t, err, "unknown field", "a list is addressed by position")
}

// With nothing typed, a reference in a scope of its own is offered "/", the project,
// when something it can name sits outside that scope; never when nothing does.
func TestCompleteOffersTheWayOutOfAScope(t *testing.T) {
	fs := scopedFS(t)
	assert.NilError(t, fs.WriteFile("/namespace/shop/namespace/eu/proxy/inner.yaml", []byte("forward:\n  service:\n    name: rates\n"), 0o644))
	assert.NilError(t, fs.WriteFile("/namespace/shop/proxy/mid.yaml", []byte("forward:\n  service:\n    name: eu/rates\n"), 0o644))
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	vat := []string{"namespace", "shop", "namespace", "eu", "function", "vat"}
	tier := []string{"namespace", "shop", "function", "tier-check"}
	service := []string{"forward", "service", "name"}

	type outCase struct {
		res, field []string
		partial    string
		want       []string
	}
	for _, c := range []outCase{
		{vat, []string{"package"}, "", []string{"/"}},
		{tier, []string{"package"}, "", []string{"shoplib", "eu/", "/"}},
		{tier, []string{"package"}, "s", []string{"shoplib"}},
		{[]string{"function", "checkout"}, []string{"package"}, "", []string{"paylib", "shop/"}},
		{[]string{"namespace", "shop", "namespace", "eu", "proxy", "inner"}, service, "", []string{"rates"}},
		{[]string{"namespace", "shop", "proxy", "mid"}, service, "", []string{"eu/"}},
	} {
		got, err := s.Complete(c.res, c.field, c.partial)
		assert.NilError(t, err)
		assert.DeepEqual(t, got, c.want)
	}
}

// A key being typed has no colon yet, so its document does not parse; the position
// still names the mapping the key goes in, and that mapping completes.
func TestAKeyBeingTypedIsPlaced(t *testing.T) {
	fs := scopedFS(t)
	typed := "package: paylib\ndatabase:\n    orders: {}\n    le\nauthorizer: /shop/tier-check\n"
	assert.NilError(t, fs.WriteFile("/function/checkout.yaml", []byte(typed), 0o644))
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	fn := []string{"function", "checkout"}

	type atCase struct {
		line, column int
		want         []string
	}
	for _, c := range []atCase{
		{4, 7, []string{"database"}},
		{4, 5, []string{"database"}},
		{3, 6, []string{"database", "orders"}},
		{1, 3, []string{"package"}},
		{5, 1, []string{}},
	} {
		at, err := s.FieldAt(fn, c.line, c.column)
		assert.NilError(t, err)
		assert.DeepEqual(t, at, c.want)
	}
	got, err := s.Complete(fn, []string{"database"}, "le")
	assert.NilError(t, err)
	assert.DeepEqual(t, got, []string{"ledger"})
}

// A document that does not parse says so where it breaks, rather than reading as an
// empty one that misses every required field, which a form would then save over it.
func TestADocumentThatDoesNotParseSaysWhere(t *testing.T) {
	fs := scopedFS(t)
	assert.NilError(t, fs.WriteFile("/function/checkout.yaml", []byte("description: d\nauthorizer: /shop/tier-check\npackage: [paylib\n"), 0o644))
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	fn := []string{"function", "checkout"}

	assert.Assert(t, s.Exists(fn))
	_, err = s.Get(fn, nil)
	var bad *yaseer.YAMLError
	assert.Assert(t, errors.As(err, &bad), "%v", err)
	assert.Equal(t, bad.FilePath, "/function/checkout.yaml")
	assert.Equal(t, bad.Line, 3, "the line the broken value is on")
	assert.Equal(t, bad.Error(), "error parsing YAML file '/function/checkout.yaml' at line 3: did not find expected ',' or ']'", "the message names the line it carries")

	issues := s.ValidateResource(fn)
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.Equal(t, issues[0].File, "/function/checkout.yaml")
	assert.Equal(t, issues[0].Line, 3)
	assert.Assert(t, issues[0].Field != nil && len(issues[0].Field) == 0, "the whole resource, not null")
	assert.Assert(t, !strings.Contains(issues[0].Message, "required"), issues[0].Message)

	_, err = s.Validate(context.Background(), schema.CompileOptions{Project: testProject, Branch: "main"})
	var at *engine.LocatedError
	assert.Assert(t, errors.As(err, &at), "%v", err)
	assert.Equal(t, at.File, "/function/checkout.yaml")
	assert.Equal(t, at.Line, 3)
	assert.Assert(t, !strings.Contains(err.Error(), "required attribute"), err.Error())
}

// A compile error names the file and the field: a reference that names nothing, which
// the compile meets where it has no source, as much as a value the loader refused.
func TestACompileErrorNamesItsFileAndField(t *testing.T) {
	type compileCase struct {
		file, was, is string
		field         []string
		reference     bool
	}
	for _, c := range []compileCase{
		{"/function/checkout.yaml", "package: paylib\n", "package: nothing-here\n", []string{"package"}, true},
		{"/namespace/shop/function/notify.yaml", "package: notify-code\n", "package: nothing\n", []string{"package"}, true},
		{"/function/checkout.yaml", "timeout: 20s\n", "timeout: banana\n", []string{"execution", "timeout"}, false},
		{"/function/checkout.yaml", "package: paylib\n", "", []string{"package"}, false},
	} {
		t.Run(c.file+" "+c.is, func(t *testing.T) {
			fs := fsys.NewMem()
			assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
			was, err := fs.ReadFile(c.file)
			assert.NilError(t, err)
			assert.Assert(t, strings.Contains(string(was), c.was))
			assert.NilError(t, fs.WriteFile(c.file, []byte(strings.Replace(string(was), c.was, c.is, 1)), 0o644))
			s, err := schema.NewSession(fs, "/")
			assert.NilError(t, err)

			_, err = s.Validate(context.Background(), schema.CompileOptions{Project: testProject, Branch: "main"})
			var at *engine.LocatedError
			assert.Assert(t, errors.As(err, &at), "%v", err)
			assert.Equal(t, at.File, c.file, "%v", err)
			assert.DeepEqual(t, at.Field, c.field)
			if !c.reference {
				return
			}
			err = schema.Locate(errors.Unwrap(at))
			assert.Assert(t, errors.As(err, &at), "%v", err)
			assert.Equal(t, at.File, c.file, "without a session, from the address alone")
		})
	}
	plain := errors.New("plain")
	assert.Equal(t, schema.Locate(plain), plain)
}

// A move writes again every reference it would break: those naming what moves or
// something inside it, and the relative ones what moves writes itself.
func TestAMoveRewritesWhatItWouldBreak(t *testing.T) {
	type moved struct {
		res, field []string
		is         any
	}
	type moveCase struct {
		name     string
		from, to []string
		want     []moved
	}
	checkout := []string{"function", "checkout"}
	for _, c := range []moveCase{
		{"into a scope", []string{"package", "paylib"}, []string{"namespace", "shop", "package", "paylib"}, []moved{
			{checkout, []string{"package"}, "shop/paylib"},
		}},
		{"an access entry filed under the old name gains one", []string{"database", "orders"}, []string{"database", "books"}, []moved{
			{checkout, []string{"database", "orders", "name"}, "books"},
			{checkout, []string{"database", "orders", "ops"}, []any{"get"}},
		}},
		{"a scope, and everything named inside it", []string{"namespace", "shop"}, []string{"namespace", "store"}, []moved{
			{checkout, []string{"authorizer"}, "/store/tier-check"},
			{[]string{"proxy", "edge"}, []string{"forward", "service", "name"}, "/store/eu/rates"},
			{[]string{"namespace", "store", "namespace", "eu", "function", "vat"}, []string{"package"}, "/store/shoplib"},
			{[]string{"namespace", "store", "function", "tier-check"}, []string{"package"}, "shoplib"},
		}},
		{"out of a scope, its own relative references with it", []string{"namespace", "shop", "function", "tier-check"}, []string{"function", "tier-check"}, []moved{
			{[]string{"function", "tier-check"}, []string{"package"}, "shop/shoplib"},
			{checkout, []string{"authorizer"}, "/tier-check"},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := scoped(t)
			assert.NilError(t, s.Set(checkout, []string{"database"}, map[string]any{"orders": map[string]any{"ops": []any{"get"}}}))
			assert.NilError(t, s.Move(c.from, c.to))
			for _, m := range c.want {
				got, err := s.Get(m.res, m.field)
				assert.NilError(t, err, "%v %v", m.res, m.field)
				assert.DeepEqual(t, got, m.is)
			}
			for _, res := range [][]string{checkout, {"proxy", "edge"}} {
				for _, issue := range s.ValidateResource(res) {
					assert.Assert(t, !strings.HasPrefix(issue.Message, "no "), "%v: %v", res, issue)
				}
			}
		})
	}
}

func TestValidateFieldChecksAReferenceWhereItLooks(t *testing.T) {
	s := scoped(t)
	fn := []string{"function", "checkout"}

	assert.NilError(t, s.ValidateField(fn, []string{"authorizer"}, "shop/tier-check"))
	assert.ErrorContains(t, s.ValidateField(fn, []string{"authorizer"}, "tier-check"), `no function named "tier-check" in scope`,
		"a name is looked for in its own scope only")
	assert.ErrorContains(t, s.ValidateField(fn, []string{"authorizer"}, "vat"), `no function named "vat" in scope`)
	assert.ErrorContains(t, s.ValidateField(fn, []string{"package"}, "shoplib"), `no package named "shoplib"`)
	assert.NilError(t, s.ValidateField([]string{"proxy", "edge"}, []string{"forward", "service", "name"}, "/shop/eu/rates"))
	assert.ErrorContains(t, s.ValidateField([]string{"proxy", "edge"}, []string{"forward", "service", "name"}, "rates"), `no service named "rates"`)

	for _, res := range [][]string{fn, {"proxy", "edge"}, {"namespace", "shop", "namespace", "eu", "function", "vat"}} {
		for _, issue := range s.ValidateResource(res) {
			assert.Assert(t, !strings.HasPrefix(issue.Message, "no "), "%v: %v", res, issue)
		}
	}
}

func TestValidateTheProjectsOwnDocument(t *testing.T) {
	s := scoped(t)
	root := s.Root()

	assert.NilError(t, s.ValidateField(root, []string{"name"}, "shop-app"))
	assert.Assert(t, s.ValidateField(root, []string{"name"}, "Not A Label") != nil, "a project name that is no DNS label")
	assert.ErrorContains(t, s.ValidateField(root, []string{"nmae"}, "x"), "unknown field")
	assert.Equal(t, len(s.ValidateResource(root)), 0)

	assert.NilError(t, s.Set(root, []string{"name"}, "Not A Label"))
	issues := s.ValidateResource(root)
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.DeepEqual(t, issues[0].Field, []string{"name"})
}

func TestNestedScopesByName(t *testing.T) {
	s := scoped(t)

	names, err := s.Names("function", "shop/eu")
	assert.NilError(t, err)
	assert.DeepEqual(t, names, []string{"vat"})
	names, err = s.Names("namespace", "shop")
	assert.NilError(t, err)
	assert.DeepEqual(t, names, []string{"eu"})

	at, err := s.Address("namespace", "eu", "shop")
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{"namespace", "shop", "namespace", "eu"})
	assert.Assert(t, s.Exists(at))

	loc, err := s.Location([]string{"namespace", "shop", "function", "new"})
	assert.NilError(t, err)
	assert.Equal(t, loc, "namespace/shop/function/new.yaml")
}

func TestJSONSchemaMarksIdentityAndKeyReferences(t *testing.T) {
	raw, err := schema.JSONSchema()
	assert.NilError(t, err)
	var doc map[string]any
	assert.NilError(t, json.Unmarshal(raw, &doc))
	fn := doc["$defs"].(map[string]any)["Function"].(map[string]any)
	props := fn["properties"].(map[string]any)

	assert.Equal(t, props["id"].(map[string]any)["x-tau-identity"], "id")
	assert.Equal(t, props["name"].(map[string]any)["x-tau-identity"], "name")
	assert.Equal(t, props["description"].(map[string]any)["x-tau-identity"], nil)

	db := props["database"].(map[string]any)
	assert.DeepEqual(t, db["propertyNames"].(map[string]any)["x-tau-ref"],
		map[string]any{"group": "database", "name-from": "name"})
	entry := db["additionalProperties"].(map[string]any)["properties"].(map[string]any)
	assert.DeepEqual(t, entry["name"].(map[string]any)["x-tau-ref"], map[string]any{"group": "database"})
	assert.Equal(t, entry["name"].(map[string]any)["x-tau-identity"], nil, "an entry's name is no resource's")
}

// An issue says where its field is written, and a position in a resource's document
// says which field is written there.
func TestAnIssueIsPlacedAndAPositionNamesItsField(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	fn := []string{"function", "checkout"}
	assert.NilError(t, s.Set(fn, []string{"execution", "timeout"}, "banana"))

	issues := s.ValidateResource(fn)
	assert.Equal(t, len(issues), 1, "%v", issues)
	assert.DeepEqual(t, issues[0].Field, []string{"execution", "timeout"})
	assert.Equal(t, issues[0].File, "/function/checkout.yaml")
	assert.Equal(t, issues[0].Line, 6)
	assert.Equal(t, issues[0].Column, 14)

	at, err := s.FieldAt(fn, 6, 14)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{"execution", "timeout"})
	at, err = s.FieldAt(fn, 13, 15)
	assert.NilError(t, err)
	assert.DeepEqual(t, at, []string{"cache", "sessions", "name"})
	_, err = s.FieldAt([]string{"nope"}, 1, 1)
	assert.Assert(t, err != nil)
}

// A document that writes its own name is given the new one by a move; one that writes
// none is given none.
func TestAMoveWritesTheNameADocumentCarries(t *testing.T) {
	fs := fsys.NewMem()
	assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	assert.NilError(t, s.Move([]string{"namespace", "shop"}, []string{"namespace", "store"}))
	got, err := s.Get([]string{"namespace", "store"}, []string{"name"})
	assert.NilError(t, err)
	assert.Equal(t, got, "store")

	assert.NilError(t, s.Move([]string{"function", "checkout"}, []string{"function", "buy"}))
	_, err = s.Get([]string{"function", "buy"}, []string{"name"})
	assert.Assert(t, err != nil, "a document that wrote no name was given one")
}

// A move refuses a name the kind's name rule refuses, before it moves anything.
func TestAMoveRefusesANameTheKindRefuses(t *testing.T) {
	s := scoped(t)
	checkout := []string{"function", "checkout"}
	assert.Assert(t, s.ValidateField(checkout, []string{"name"}, "Bad Name!") != nil)
	err := s.Move(checkout, []string{"function", "Bad Name!"})
	assert.ErrorContains(t, err, "is not a name for it")
	assert.Assert(t, s.Exists(checkout))
	assert.NilError(t, s.Move(checkout, []string{"function", "buy"}))
}

// A fork takes text whole, comments and layout included, and replaces, rewrites or
// deletes a document that does not parse without reading it; Merge carries each.
func TestAForkWritesTextWholeAndMendsWhatDoesNotParse(t *testing.T) {
	const broken = "description: d\npackage: [paylib\n"
	open := func(t *testing.T) (*schema.Session, []byte) {
		t.Helper()
		fs := fsys.NewMem()
		assert.NilError(t, copyTree(fs, "../fixtures/basic", "/"))
		good, err := fs.ReadFile("/function/checkout.yaml")
		assert.NilError(t, err)
		assert.NilError(t, fs.WriteFile("/function/checkout.yaml", []byte(broken), 0o644))
		s, err := schema.NewSession(fs, "/")
		assert.NilError(t, err)
		return s, good
	}
	fn := []string{"function", "checkout"}

	t.Run("setText", func(t *testing.T) {
		s, good := open(t)
		fork, err := s.Fork()
		assert.NilError(t, err)
		typed := strings.Replace(string(good), "description:", "# typed by hand\ndescription:", 1)
		assert.NilError(t, fork.SetResourceText(fn, []byte(typed)))
		_, text, err := fork.Serialize(fn)
		assert.NilError(t, err)
		assert.Equal(t, string(text), typed)
		assert.NilError(t, fork.Merge())
		_, text, err = s.Serialize(fn)
		assert.NilError(t, err)
		assert.Equal(t, string(text), typed, "the session after Merge holds the text as typed")
	})
	t.Run("setDoc", func(t *testing.T) {
		s, good := open(t)
		var doc map[string]any
		assert.NilError(t, yaml.Unmarshal(good, &doc))
		fork, err := s.Fork()
		assert.NilError(t, err)
		assert.NilError(t, fork.SetResource(fn, doc))
		assert.NilError(t, fork.Merge())
		got, err := s.Get(fn, []string{"package"})
		assert.NilError(t, err)
		assert.Equal(t, got, "paylib")
		assert.Equal(t, len(s.ValidateResource(fn)), 0)
	})
	t.Run("delete", func(t *testing.T) {
		s, _ := open(t)
		fork, err := s.Fork()
		assert.NilError(t, err)
		assert.NilError(t, fork.Delete(fn, nil))
		assert.Assert(t, !fork.Exists(fn))
		assert.NilError(t, fork.Merge())
		assert.Assert(t, !s.Exists(fn))
	})
}
