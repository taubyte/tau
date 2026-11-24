//go:build dreaming

package dream_test

import (
	"testing"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The smallest project that exercises the whole path, compiled by tcc as a build
// compiles it: one function, one gateway, one name.
const projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"

// zoneID is the project's own zone, `example.com`. It is a constant because
// more than one fixture in this package puts a name in it.
const zoneID = "ef9d2190-bc23-8f1f-b2bd-795167dbb307"

// checkoutID is the one function compiled() declares, and checkoutPackageID what it
// runs.
const (
	checkoutID        = "6dfadd7a-8f79-882d-b5d2-099f33c4c7d8"
	checkoutPackageID = "98df943a-a1dd-8f8c-b462-ee908b5868b9"
)

func compiled(t testing.TB) []byte {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range map[string]string{
		"/project.yaml":               "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n",
		"/package/checkout-code.yaml": "id: " + checkoutPackageID + "\ntype: wasm\nsource: services/checkout\n",
		"/function/checkout.yaml": "id: " + checkoutID + "\npackage:\n    name: checkout-code\n" +
			"execution:\n    call: handle\n    timeout: 5s\n    memory: 32MB\n",
		"/gateway/shop.yaml": "id: 2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45\nroutes:\n    - path: /\n      match: prefix\n" +
			"      handler:\n          function:\n              name: checkout\n",
		"/zone/example-com.yaml": "id: " + zoneID + "\nfqdn: example.com\ninject:\n    - name: shop\n      to:\n          gateway: shop\n",
	} {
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
