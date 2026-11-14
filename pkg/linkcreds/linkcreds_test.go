package linkcreds

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestALinkIsNamedPerProjectAndRepositoryHoweverItIsSpelled(t *testing.T) {
	a := Name("QmShop", "github.com/Acme/Shop")
	require.Equal(t, a, Name("QmShop", " github.com/acme/shop/ "))
	require.NotEqual(t, a, Name("QmShop", "github.com/acme/shop-code"))
	require.NotEqual(t, a, Name("QmOther", "github.com/acme/shop"), "two projects sharing a repository share no credentials")
	require.True(t, strings.HasPrefix(a, Prefix+"QmShop/"))
	require.Len(t, a, len(Prefix+"QmShop/")+64)
}
