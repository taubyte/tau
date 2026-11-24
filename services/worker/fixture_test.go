package worker

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The smallest projects exercising the whole path, declared as an author declares
// them and compiled by tcc as a build compiles them.

const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	secretID  = "55802f1c-7404-8477-9634-09040ec30f24"

	// codePackageID is the package every function here runs, and imagePackageID the
	// image every service does.
	codePackageID  = "f8a23034-a91f-8812-b697-51c8e2327bad"
	imagePackageID = "6e012f95-c051-8882-b456-e9d2e405fcd9"
)

const (
	projectYAML = "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"
	codeYAML    = "id: " + codePackageID + "\ntype: wasm\n"
	runsCode    = "package:\n    name: code\nexecution:\n    call: handle\n    timeout: 5s\n    memory: 32MB\n"
	servesCode  = "package:\n    name: code\nexecution:\n    memory: 32MB\nscale:\n    min: 1\n    max: 1\n"
)

// compiledFrom is a project's yaml, by path, as the bytes manifests holds.
func compiledFrom(t testing.TB, docs map[string]string) []byte {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range docs {
		require.NoError(t, afero.WriteFile(fs, path, []byte(doc), 0o644))
	}
	c, err := schema.New(schema.WithVirtual(fs, "/"), schema.WithBranch("main"), schema.WithProject(projectID))
	require.NoError(t, err)
	obj, _, err := c.Compile(t.Context())
	require.NoError(t, err)
	mapped, err := specs.Map(obj)
	require.NoError(t, err)
	b, err := specs.Encode(mapped)
	require.NoError(t, err)
	return b
}

func compiled(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":           projectYAML,
		"/package/code.yaml":      codeYAML,
		"/function/checkout.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\n" + runsCode,
		"/gateway/shop.yaml": "id: 2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45\nroutes:\n" +
			"    - path: /\n      match: prefix\n      handler:\n          function:\n              name: checkout\n",
		"/zone/example-com.yaml": "id: ef9d2190-bc23-8f1f-b2bd-795167dbb307\nfqdn: example.com\ninject:\n" +
			"    - name: shop\n      to:\n          gateway: shop\n",
	})
}

func workerTarget() specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: "function", Name: "checkout"}
}
