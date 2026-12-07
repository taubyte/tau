package schema_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/spf13/afero"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

func scoped(t *testing.T) *schema.Session {
	t.Helper()
	fs := afero.NewMemMapFs()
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
	} {
		assert.NilError(t, afero.WriteFile(fs, p, []byte(c), 0o644))
	}
	s, err := schema.NewSession(fs, "/")
	assert.NilError(t, err)
	return s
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
