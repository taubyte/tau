package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// sent is a publisher that keeps what it was handed.
type sent struct{ labels []string }

func (s *sent) Publish(_ context.Context, grant invoke.Grant, _ []byte) error {
	s.labels = append(s.labels, grant.Label)
	return nil
}

// A stream and a bus are both published to, each by its own publisher, and a bus on
// a node that runs none says so.
func TestABusAndAStreamArePublishedToApart(t *testing.T) {
	ctx := t.Context()
	streams, buses := &sent{}, &sent{}
	b := capabilities{streams: streams}
	require.NoError(t, b.Publish(ctx, invoke.Grant{Kind: specs.KindStream, Label: "orders"}, nil))
	require.ErrorIs(t, b.Publish(ctx, invoke.Grant{Kind: specs.KindBus, Label: "chat"}, nil), ErrNoBus)

	b.bus = buses
	require.NoError(t, b.Publish(ctx, invoke.Grant{Kind: specs.KindBus, Label: "chat"}, nil))
	require.Equal(t, []string{"orders"}, streams.labels)
	require.Equal(t, []string{"chat"}, buses.labels)
}
