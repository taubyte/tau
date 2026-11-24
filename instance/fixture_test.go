package instance

import (
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/spf13/afero"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// The smallest projects exercising the whole path, declared as an author declares
// them and compiled by tcc as a build compiles them. The workload of the first is a
// service on an image, which somebody else built, so nothing has to build it for a
// node to resolve it.

const (
	projectID = "09b83a85-a957-8020-b4be-3f4bc085572b"
	secretID  = "55802f1c-7404-8477-9634-09040ec30f24"

	// codePackageID is the package every function here runs, and imagePackageID the
	// image every service does.
	codePackageID  = "f8a23034-a91f-8812-b697-51c8e2327bad"
	imagePackageID = "6e012f95-c051-8882-b456-e9d2e405fcd9"
)

const projectYAML = "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"

// compiledFrom is a project's yaml, by path, compiled by tcc as a build compiles
// it, as the bytes manifests holds. A document that names no id is given one of
// its path's.
func compiledFrom(t testing.TB, docs map[string]string) []byte {
	t.Helper()
	fs := afero.NewMemMapFs()
	for path, doc := range docs {
		if path != "/project.yaml" && !strings.HasPrefix(doc, "id: ") {
			doc = "id: " + uuid.NewSHA1(uuid.NameSpaceURL, []byte(path)).String() + "\n" + doc
		}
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

// onAnImage is a service on the image package, its ports as written.
func onAnImage(ports string) string {
	return "package:\n    name: image\n" + ports + "execution:\n    memory: 64MB\nscale:\n    min: 1\n    max: 1\n"
}

func imageOf(image string) string {
	return "id: " + imagePackageID + "\ntype: oci\nsource:\n    image: " + image + "\n"
}

func compiled(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":          projectYAML,
		"/package/image.yaml":    imageOf("ghcr.io/acme/checkout:1"),
		"/service/checkout.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\n" + onAnImage("ports:\n    http:\n        number: 8080\n"),
		"/gateway/shop.yaml": "id: 2b9fa01e-0ba2-8ba4-810a-df7fc5c1ae45\nroutes:\n    - path: /\n      match: prefix\n" +
			"      handler:\n          service:\n              name: checkout\n              port: http\n",
		"/zone/example-com.yaml": "id: ef9d2190-bc23-8f1f-b2bd-795167dbb307\nfqdn: example.com\ninject:\n" +
			"    - name: shop\n      to:\n          gateway: shop\n",
	})
}

func workerTarget() specs.Address {
	return specs.Address{Project: "shop", Environment: "prod", Kind: "service", Name: "checkout"}
}

// builtByThePlatform is a project whose one function runs a package the platform
// builds, so the only seam it needs is the plm service's.
func builtByThePlatform(t testing.TB) []byte {
	t.Helper()
	return compiledFrom(t, map[string]string{
		"/project.yaml":        projectYAML,
		"/package/code.yaml":   "id: " + codePackageID + "\ntype: wasm\n",
		"/function/built.yaml": "id: 6dfadd7a-8f79-882d-b5d2-099f33c4c7d8\npackage:\n    name: code\nexecution:\n    call: handle\n    timeout: 5s\n    memory: 32MB\n",
	})
}

// quoted is lines as a yaml list, each quoted.
func quoted(lines []string) string {
	var out strings.Builder
	for _, l := range lines {
		out.WriteString("    - " + strconv.Quote(l) + "\n")
	}
	return out.String()
}
