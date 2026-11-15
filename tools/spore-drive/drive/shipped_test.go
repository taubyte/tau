package drive

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance/dream"
)

// The names spore-drive writes, and which serve HTTP, are what tau's services say
// of themselves.
func TestTheServicesSporeDriveNamesAreTheOnesTauShips(t *testing.T) {
	ships := map[string]bool{}
	for _, s := range (dream.Shipped{}).Hand().All {
		ships[s.Descriptor().Name] = s.Descriptor().Public
	}
	require.Equal(t, ships, tauShips)
}
