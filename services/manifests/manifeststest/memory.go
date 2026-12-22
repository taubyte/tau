package manifeststest

import (
	"testing"

	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/client"
)

// Memory is manifests' table in memory, for the test of a package handed the table
// it reads projects through: it holds what the test publishes and answers as
// manifests does.
func Memory(t testing.TB) client.Table {
	t.Helper()
	s, err := manifests.NewState(manifests.WithStore(manifests.NewMemStore()))
	if err != nil {
		t.Fatal(err)
	}
	return s
}
