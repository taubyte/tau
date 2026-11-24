package engine

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/specs"
)

func TestANarrowedToolGrantIsRefusedByName(t *testing.T) {
	why := unservable(specs.Reach{Kind: mcpKind, Label: "tools", Ops: []string{"call"}, Tools: []string{"refund"}}, specs.Resource{})
	require.Contains(t, why, "narrowed to the tools [refund]")

	require.Empty(t, unservable(specs.Reach{Kind: mcpKind, Label: "tools", Ops: []string{"call"}}, specs.Resource{}),
		"an entry on the whole catalogue is what the author asked for, and is served")
}
