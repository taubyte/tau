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
	for _, d := range (dream.Shipped{}).Hand().Descriptors() {
		ships[d.Name] = d.Public
	}
	require.Equal(t, ships, tauShips)
}
