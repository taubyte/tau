package schema_test

import (
	"context"
	"testing"

	"github.com/spf13/afero"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"gotest.tools/v3/assert"
)

// gatewayWith compiles one gateway. A gateway has routes or a router, and a route ends
// in a handler.
func gatewayWith(t *testing.T, body string) error {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range map[string]string{
		"/package/wasm.yaml":  standingPackages["/package/wasm.yaml"],
		"/project.yaml":       "environments:\n    prod:\n        branches: [\"*\"]\nname: p\n",
		"/function/edge.yaml": "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage:\n    name: wasm\nimplements: gateway-router\nexecution:\n    call: route\n    timeout: 1s\n    memory: 16MB\n",
		"/function/api.yaml":  "id: 7cb45ede-13c8-86c2-9ee6-b1f21bd3f584\npackage:\n    name: wasm\nexecution:\n    call: api\n    timeout: 1s\n    memory: 16MB\n",
		"/gateway/g.yaml":     "id: c1dca2d7-8956-8cbb-ad51-e0056e796a49\n" + body,
	} {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	_, _, err = c.Compile(context.Background())
	return err
}

func TestAGatewayRoutesOneWay(t *testing.T) {
	// a function routes everything: no path, no match, no handler
	assert.NilError(t, gatewayWith(t, "router:\n    name: edge\n"))

	// or routes, tried in order, each ending at a handler
	assert.NilError(t, gatewayWith(t, "routes:\n    - path: /api\n      handler:\n          function:\n              name: api\n    - path: /\n      handler:\n          function:\n              name: edge\n"))

	// BOTH is two answers and no rule saying which wins; NEITHER is a name with nothing
	// behind it. Routing is one choice, so neither compiles; routes listing none do,
	// and the audit refuses them.
	assert.ErrorContains(t, gatewayWith(t, "router:\n    name: edge\nroutes:\n    - path: /\n      handler:\n          function:\n              name: api\n"),
		"router and routes each match, and only one may be set")
	assert.ErrorContains(t, gatewayWith(t, "description: nothing\n"), "attribute routing has an empty key")
	assert.ErrorContains(t, gatewayWith(t, "router: {}\n"), "router/name")
	assert.DeepEqual(t, brokenTitles(auditGateway(t, "routes: []\n")), []string{"serves nothing"})

	// a route ends in a handler, never a router
	err := gatewayWith(t, "routes:\n    - path: /\n      router:\n          name: edge\n")
	assert.ErrorContains(t, err, "unknown key 'router'")
	assert.ErrorContains(t, gatewayWith(t, "routes:\n    - path: /\n"), "handler/kind")
}

// A route an earlier one always answers first is one nothing reaches.
func TestARouteTheOneBeforeAlwaysAnswersIsRefused(t *testing.T) {
	route := func(path, extra string) string {
		return "    - path: " + path + "\n" + extra + "      handler:\n          function:\n              name: api\n"
	}
	type testCase struct {
		routes string
		broken []string
	}
	for _, c := range []testCase{
		{route("/", "") + route("/api", ""), []string{"route #2 (/api) is never reached"}},
		{route("/api", "") + route("/api/v1", ""), []string{"route #2 (/api/v1) is never reached"}},
		{route("/api", "") + route("/apis", ""), nil},
		{route("/api/v1", "") + route("/api", ""), nil},
		{route("/", "      methods: [GET]\n") + route("/api", ""), nil},
		{route("/", "") + route("/api", "      methods: [GET]\n"), []string{"route #2 (/api) is never reached"}},
		{route("/a", "      match: exact\n") + route("/a", "      match: exact\n"), []string{"route #2 (/a) is never reached"}},
		{route("/a", "      match: exact\n") + route("/a/b", ""), nil},
		{route("/", "") + route("^/x$", "      match: regex\n"), nil},
	} {
		assert.DeepEqual(t, brokenTitles(auditGateway(t, "routes:\n"+c.routes)), c.broken)
	}
}

func brokenTitles(fs []schema.Finding) []string {
	var out []string
	for _, f := range fs {
		if f.Severity == schema.Broken {
			out = append(out, f.Title)
		}
	}
	return out
}

func TestARouterIsTypedByItsWorld(t *testing.T) {
	assert.NilError(t, gatewayWith(t, "router:\n    name: edge\n"))

	found := false
	for _, f := range auditGateway(t, "router:\n    name: api\n") {
		if f.Severity == schema.Broken {
			found = true
		}
	}
	assert.Assert(t, found, "a plain handler named as a router is not reported")
}

func auditGateway(t *testing.T, body string) []schema.Finding {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range map[string]string{
		"/package/wasm.yaml":  standingPackages["/package/wasm.yaml"],
		"/project.yaml":       "environments:\n    prod:\n        branches: [\"*\"]\nname: p\n",
		"/function/edge.yaml": "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage:\n    name: wasm\nimplements: gateway-router\nexecution:\n    call: route\n    timeout: 1s\n    memory: 16MB\n",
		"/function/api.yaml":  "id: 7cb45ede-13c8-86c2-9ee6-b1f21bd3f584\npackage:\n    name: wasm\nexecution:\n    call: api\n    timeout: 1s\n    memory: 16MB\n",
		"/gateway/g.yaml":     "id: c1dca2d7-8956-8cbb-ad51-e0056e796a49\n" + body,
	} {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)
	return schema.Audit(obj.Flat(), nil)
}

func TestARouterCanLiveInAnotherNamespace(t *testing.T) {
	fs := afero.NewMemMapFs()
	for path, doc := range map[string]string{
		"/package/wasm.yaml": standingPackages["/package/wasm.yaml"],
		"/project.yaml":      "environments:\n    prod:\n        branches: [\"*\"]\nname: p\n",
		// same NAME in two scopes: only the namespace tells them apart
		"/function/edge.yaml":                "id: 2dc0e53b-a21a-8576-87ed-bbb7900e9bcb\npackage:\n    name: wasm\nexecution:\n    call: nope\n    timeout: 1s\n    memory: 16MB\n",
		"/namespace/shop/meta.yaml":          "id: f93351e4-d0e4-8f0e-bf20-0489f075a7dc\n",
		"/namespace/shop/function/edge.yaml": "id: 7cb45ede-13c8-86c2-9ee6-b1f21bd3f584\npackage:\n    name: wasm\nimplements: gateway-router\nexecution:\n    call: route\n    timeout: 1s\n    memory: 16MB\n",
		"/gateway/g.yaml":                    "id: c1dca2d7-8956-8cbb-ad51-e0056e796a49\nrouter:\n    namespace: /shop\n    name: edge\n",
	} {
		assert.NilError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithProject(testProject), schema.WithVirtual(fs, "/"), schema.WithBranch("main"))
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	assert.NilError(t, err)

	// it resolved to the one in /shop, not the root one that implements `handler`
	var to string
	for _, rel := range schema.Relations(obj.Flat()) {
		if rel.Class == schema.Handoff {
			for _, r := range schema.Resources(obj.Flat()) {
				if r.ID == rel.To {
					to = r.Scope + ":" + r.Kind + "/" + r.Name
				}
			}
		}
	}
	assert.Equal(t, to, "shop:function/edge", "the namespace decides which `edge` routes")

	// and the world was checked against THAT one, so the root's plain handler is not
	// mistaken for a router
	for _, f := range schema.Audit(obj.Flat(), nil) {
		assert.Assert(t, f.Severity != schema.Broken, "%v", f)
	}
}

func TestEveryReferenceCanSayWhere(t *testing.T) {
	var missing []string
	for _, r := range schema.References() {
		if r.Namespace == "" {
			missing = append(missing, r.On+"."+r.Field)
		}
	}
	assert.DeepEqual(t, missing, []string(nil))
}
