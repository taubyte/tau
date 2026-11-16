package forge

import (
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// forge asks the git hosts by host: which driver answers is the node's binding
// (services/forge/client/drivers), never a driver or a provider SDK named here.
func TestForgeNamesNoGitHost(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi os.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, parser.ImportsOnly)
	require.NoError(t, err)
	require.NotEmpty(t, pkgs)

	for _, pkg := range pkgs {
		for name, f := range pkg.Files {
			for _, spec := range f.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				require.NoError(t, err)
				require.NotContains(t, path, "go-github", name)
				if rest, ok := strings.CutPrefix(path, "github.com/taubyte/tau/services/forge/client/"); ok {
					require.Equal(t, "drivers", rest, "%s imports the git host driver %s", name, path)
				}
				require.NotEqual(t, "github.com/taubyte/tau/services/plm/jobs", path, "%s reaches plm's queue other than over p2p", name)
			}
		}
	}
}
