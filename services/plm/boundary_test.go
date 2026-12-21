package plm

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The trust boundary as a test: the public role may not import the private one,
// the private role may not import pkg/http, and the dial adapters may import
// neither role. It reads each package's own imports, not its transitive set,
// since net/http appears below p2p/rpc.
const (
	buildPkg   = "github.com/taubyte/tau/services/plm"
	jobsPkg    = buildPkg + "/jobs"
	ingressPkg = buildPkg + "/ingress"
	clientPkg  = buildPkg + "/client"
)

// imports returns the import paths of the non-test files in dir, and whether dir
// exists. It checks it read every file present, since every check here is an
// absence.
func imports(t *testing.T, dir string) ([]string, bool) {
	t.Helper()

	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, false
	}

	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, dir, func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ImportsOnly)
	require.NoError(t, err)

	var read, out []string
	for _, pkg := range pkgs {
		for name, f := range pkg.Files {
			read = append(read, filepath.Base(name))
			for _, spec := range f.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				require.NoError(t, err)
				out = append(out, path)
			}
		}
	}

	var there []string
	for name := range sources(t, dir) {
		there = append(there, name)
	}
	require.ElementsMatch(t, there, read,
		"the import scan of %s read a different set of files than the directory holds — a file "+
			"it skips is a file every check below is blind to, and every check below is an "+
			"absence", dir)

	return out, true
}

// sources returns the text of the non-test .go files in dir.
func sources(t *testing.T, dir string) map[string]string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	out := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		require.NoError(t, err)
		out[e.Name()] = string(b)
	}
	return out
}

func requireNoImport(t *testing.T, paths []string, banned, why string) {
	t.Helper()
	for _, p := range paths {
		if p == banned || strings.HasPrefix(p, banned+"/") {
			t.Fatalf("import of %q is not allowed here: %s", p, why)
		}
	}
}

func TestTheDescriptorImportsOnlyTheProtocol(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("client", "descriptor.go"), nil, parser.ImportsOnly)
	require.NoError(t, err)
	var got []string
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		require.NoError(t, err)
		got = append(got, path)
	}
	require.ElementsMatch(t, []string{
		"github.com/taubyte/tau/core/service",
		"github.com/taubyte/tau/p2p/rpc",
		"github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1/plmv1connect",
	}, got)
}

func TestThePrivateRoleHasNoIngress(t *testing.T) {
	paths, ok := imports(t, "jobs")
	require.True(t, ok, "the jobs package must exist")

	requireNoImport(t, paths, "github.com/taubyte/tau/pkg/http",
		"IngressNone means no HTTP listener; a route added here would face whatever reaches the node")
	requireNoImport(t, paths, ingressPkg,
		"the private role must not depend on the public one")
	requireNoImport(t, paths, "github.com/taubyte/tau/legacy",
		"nothing new imports v1's frozen address space")

	for name := range sources(t, "jobs") {
		require.NotEqual(t, "ingress.go", name,
			"ingress.go exists in exactly two packages in the tree, and neither is this one")
	}
}

func TestTheDialAdaptersImportNeitherRole(t *testing.T) {
	paths, ok := imports(t, "client")
	require.True(t, ok, "the client package must exist")

	requireNoImport(t, paths, jobsPkg, "an adapter must not depend on the role that consumes it")
	requireNoImport(t, paths, ingressPkg, "an adapter must not depend on the role that consumes it")
	requireNoImport(t, paths, "github.com/taubyte/tau/services/auth",
		"dialling auth needs auth's SCHEMA, never auth's service package and the store behind it")
}

func TestThePublicRoleServesNoP2PRPC(t *testing.T) {
	paths, ok := imports(t, "ingress")
	require.True(t, ok, "the ingress package must exist")

	requireNoImport(t, paths, jobsPkg,
		"the public role must not import the private one: it would hold the queue's writer")
	requireNoImport(t, paths, "github.com/taubyte/tau/p2p/rpc",
		"the public role dials through the interfaces it declares; the pool that speaks p2p lives in client")
	requireNoImport(t, paths, "github.com/libp2p/go-libp2p/core/host",
		"a host is what a p2p listener is mounted on, and this role has none")
	requireNoImport(t, paths, "github.com/taubyte/tau/legacy",
		"nothing new imports v1's frozen address space")
	requireNoImport(t, paths, "gopkg.in/go-playground/webhooks.v5",
		"the library v1 verifies webhooks with is sha1-only and skips the MAC on an empty secret")

	// A listener added here without touching the descriptor is caught by the
	// source; jobs's test checks the other direction.
	for name, src := range sources(t, "ingress") {
		require.NotContains(t, src, "rpc.Listen(",
			"%s mounts a p2p listener on the public role; plm.proto's header is explicit that it has none", name)
	}

	// And the positive half: IngressPublic means there IS an ingress.go, and it
	// is the file a reviewer opens to see every route this cloud exposes.
	require.Contains(t, sources(t, "ingress"), "ingress.go",
		"the public role's routes and limits live in ingress.go, as they do in gateway's")
}

func TestTheIdentityAdapterKnowsNoProvider(t *testing.T) {
	ingressImports, ok := imports(t, "ingress")
	require.True(t, ok)
	requireNoImport(t, ingressImports, "github.com/google/go-github",
		"ingress knows Identity, not a provider")
	requireNoImport(t, ingressImports, "github.com/taubyte/tau/services/forge/client",
		"ingress knows Identity, not how it is answered")
}
