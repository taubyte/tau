package boot

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/taubyte/tau/instance/dream"
)

func TestBootstrapAddressesNameAPeer(t *testing.T) {
	_, err := Start(t.Context(), admit(t, File{
		Root:      t.TempDir(),
		Bootstrap: []string{"/ip4/127.0.0.1/tcp/4001"},
	}), dream.Shipped{}.Hand().All)
	require.ErrorContains(t, err, "bootstrap")

	_, err = Start(t.Context(), admit(t, File{
		Root:      t.TempDir(),
		Bootstrap: []string{"not-an-address"},
	}), dream.Shipped{}.Hand().All)
	require.ErrorContains(t, err, "bootstrap")
}
