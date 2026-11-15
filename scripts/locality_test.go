package scripts

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A SERVICE NEVER ASSUMES ANOTHER IS ON ITS NODE. Services reach each other over the
// network; on one node a client may short-circuit to the service beside it, but
// only as a shortcut with the network behind it, never as the only way. What a
// node itself holds (its databases, its raft groups, its genesis file, what its
// composer handed it) is the node's, not a service's.
//
// This reads every service.Local and service.Get outside core/service and fails on
// one not listed below, and on a listed one no longer there. Each says what it is:
//
//	short-circuit   a client reaching the service beside it, the network otherwise
//	node            something the node itself holds
//	same-node       a service that does not work without another on its node: debt,
//	                each to be removed
func TestNoServiceAssumesAnotherOnItsNode(t *testing.T) {
	found, err := findLookups("..")
	if err != nil {
		t.Fatal(err)
	}
	for key, at := range found {
		if why, ok := lookups[key]; !ok {
			t.Errorf("%s: %s is a same-node lookup nobody has said why: a service reaches another over the network, "+
				"a short-circuit keeps the network behind it; list it with its reason", at, key)
		} else if why == "" {
			t.Errorf("%s is listed with no reason", key)
		}
	}
	for key := range lookups {
		if _, ok := found[key]; !ok {
			t.Errorf("lookups names %s, which is no longer there", key)
		}
	}
}

// lookups is every same-node lookup there is, and why.
var lookups = map[string]string{
	// Short-circuits: the service beside, the network otherwise.
	"pkg/secrets/nodes.go: Local[Local]":                    "short-circuit: the keyring on this node, any other dialled",
	"services/manifests/views.go: Local[Reader]":            "short-circuit: manifests on this node, any other through the views' reach",
	"services/placement/client.go: Local[*server]":          "short-circuit: placement on this node, any other through the cached client",
	"services/vault/client.go: Local[*server]":              "short-circuit: the vault on this node, any other dialled",
	"services/plm/clients/builder.go: Local[run.Builder]":   "short-circuit: the builder on this node, which a node cannot dial, any other dialled",
	"services/cm/service.go: Local[Service]":                "short-circuit: a cm client asks the cm on this node first, then every member",
	"services/worker/placement/placement.go: Local[Beside]": "short-circuit: the worker on this node is one candidate beside those placement advises",

	// The node's own.
	"services/auth/host.go: Get[raft.Groups]":               "node: its raft groups",
	"services/database/host.go: Get[raft.Groups]":           "node: its raft groups",
	"services/keyring/service.go: Get[raft.Groups]":         "node: its raft groups",
	"services/placement/service.go: Get[raft.Groups]":       "node: its raft groups",
	"services/plm/jobs/host.go: Get[raft.Groups]":           "node: its raft groups",
	"services/primitives/host.go: Get[raft.Groups]":         "node: its raft groups",
	"services/worker/service.go: Get[raft.Groups]":          "node: its raft groups",
	"services/auth/host.go: Get[service.Databases]":         "node: its replicated databases",
	"services/cm/on.go: Get[service.Databases]":             "node: its replicated databases",
	"services/cm/service.go: Get[service.Databases]":        "node: its replicated databases",
	"services/plm/jobs/host.go: Get[service.Databases]":     "node: its replicated databases",
	"services/worker/service.go: Get[service.Databases]":    "node: its replicated databases",
	"services/worker/service.go: Get[databaseService.Disk]": "node: what its databases hold on disk",
	"services/auth/keys.go: Get[*genesis.File]":             "node: the genesis file it booted with",
	"services/cm/service.go: Get[*genesis.File]":            "node: the genesis file it booted with",
	"services/keyring/genesis.go: Get[*genesis.File]":       "node: the genesis file it booted with",
	"services/auth/host.go: Get[Identity]":                  "node: the identity its composer handed it (instance.Provider)",
	"services/dns/host.go: Get[Catalog]":                    "node: the names of the services it was handed",
	"instance/dream/build.go: Local[projects.Keeper]":       "node: dream, the composer, reading auth's table on a node it composed",

	// Same-node debt: each a service that does not work without another beside it.
	"services/dns/host.go: Local[Router]":                        "same-node: dns answers from the stats view on its node when placement cannot be asked, and refuses to start without one",
	"services/dns/host.go: Local[workerBeside]":                  "same-node: dns serves the records authors declared only with a worker on its node (D42 wants them read from manifests)",
	"services/gateway/host.go: Local[Admits]":                    "same-node: a gateway admits browsers to a bus instance only with a worker on its node",
	"services/gateway/host.go: Local[Artifacts]":                 "same-node: a gateway serves a package's files only with a worker on its node",
	"services/proxy/host.go: Local[holder]":                      "same-node: a proxy learns which proxy resources to listen for only from a worker on its node (F07)",
	"services/primitives/host.go: Local[Workloads]":              "same-node: a primitives node fires cron only with a worker on its node",
	"services/worker/service.go: Local[databaseService.Service]": "same-node: a worker reaches a project's kv through the database service on its node, and opens it itself when there is none",
	"services/placement/service.go: Get[Stats]":                  "same-node: placement's collector asks the stats view on its node since when a node is gone",
}

// findLookups is every service.Local and service.Get call outside core/service, by
// file and type argument.
func findLookups(root string) (map[string]string, error) {
	fset := token.NewFileSet()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if rel != "." && (skipped(rel) || rel == filepath.Join("core", "service")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		if ast.IsGenerated(f) {
			return nil
		}
		name := importName(f, module+"core/service")
		if name == "" {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, args := call.Fun, []ast.Expr(nil)
			switch ix := fn.(type) {
			case *ast.IndexExpr:
				fn, args = ix.X, []ast.Expr{ix.Index}
			case *ast.IndexListExpr:
				fn, args = ix.X, ix.Indices
			default:
				return true
			}
			sel, ok := fn.(*ast.SelectorExpr)
			if !ok || !slices.Contains([]string{"Local", "Get"}, sel.Sel.Name) {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != name {
				return true
			}
			var typeArgs []string
			for _, a := range args {
				typeArgs = append(typeArgs, types.ExprString(a))
			}
			key := fmt.Sprintf("%s: %s[%s]", filepath.ToSlash(rel), sel.Sel.Name, strings.Join(typeArgs, ", "))
			out[key] = fset.Position(call.Pos()).String()
			return true
		})
		return nil
	})
	return out, err
}

// importName is what f calls the package at path, empty when it does not import it.
func importName(f *ast.File, path string) string {
	for _, spec := range f.Imports {
		got, err := strconv.Unquote(spec.Path.Value)
		if err != nil || got != path {
			continue
		}
		if spec.Name != nil {
			return spec.Name.Name
		}
		return filepath.Base(path)
	}
	return ""
}
