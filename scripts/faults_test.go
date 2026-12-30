package scripts

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// testNetworks are where a run's network faults reach real hosts and the packages
// that stand clouds of them up: none of it is a production node's.
var testNetworks = []string{
	"github.com/taubyte/tau/p2p/mesh",
	"github.com/taubyte/tau/p2p/peer/peertest",
	"github.com/taubyte/tau/instance/dream",
}

// NO PROGRAM THIS MODULE BUILDS CARRIES A TEST NETWORK. p2p/mesh puts dream's real
// hosts under the fault profile a run names (TAU_FAULTS); a program that linked it
// could have its node's streams refused, reset or cut by an environment variable.
//
// This lists what every main package of the module depends on and fails on a test
// network among it.
func TestNoProgramCarriesATestNetwork(t *testing.T) {
	mains, err := goList("-f", `{{if eq .Name "main"}}{{.ImportPath}}{{end}}`, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(mains) == 0 {
		t.Fatal("the module builds no program")
	}
	deps, err := goList(append([]string{"-deps"}, mains...)...)
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range testNetworks {
		if slices.Contains(deps, pkg) {
			t.Errorf("%s is linked into a program of %v: a node is never under a test's network faults", pkg, mains)
		}
	}
}

// goList is what go list prints for args from the module's root, one per line.
func goList(args ...string) ([]string, error) {
	cmd := exec.Command("go", append([]string{"list", "-e"}, args...)...)
	cmd.Dir = ".."
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}
