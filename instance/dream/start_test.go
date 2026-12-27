//go:build dreaming

package dream_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/services/dns"
)

// A cloud one of whose nodes cannot start is no cloud: Start closes what it had and
// is the error, naming the node.

func TestACloudANodeOfWhichCannotBeMadeIsRefused(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{"no-such-service"}})
	require.ErrorContains(t, err, "dream: node 0")
	require.ErrorContains(t, err, "not a service this node can run")
	require.Nil(t, u)
}

func TestACloudANodeOfWhichFailsToStartIsRefused(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
		Services: []string{service.DNS},
		Configure: func(_ int, c *instance.Config) {
			c.Sections[service.DNS] = dns.Config{MaxRecords: -1}
		},
	})
	require.ErrorContains(t, err, "dream: node 0")
	require.ErrorContains(t, err, "positive budget")
	require.Nil(t, u)
}

func TestACloudWithNowhereToKeepItsFilesIsRefused(t *testing.T) {
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "absent"))
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{})
	require.Error(t, err)
	require.Nil(t, u)
}
