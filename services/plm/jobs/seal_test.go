package jobs

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	builderv1 "github.com/taubyte/tau/pkg/proto/gen/tau/builder/v1"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	builderclient "github.com/taubyte/tau/services/builder/client"
)

// lostSeal is a builder the network loses the answer to its first seal from, after
// the seal landed.
type lostSeal struct {
	builderclient.Builder
	lost *atomic.Bool
}

func (b lostSeal) Seal(ctx context.Context, s *builderv1.Sealing) (*builderv1.Sealed, error) {
	sealed, err := b.Builder.Seal(ctx, s)
	if err == nil && b.lost.CompareAndSwap(false, true) {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
	}
	return sealed, err
}

// losingSeals is the builders a node finds, each one's first seal answer lost.
type losingSeals struct {
	Builders
	lost *atomic.Bool
}

func (b losingSeals) At(id peer.ID) (builderclient.Builder, error) {
	found, err := b.Builders.At(id)
	if err != nil {
		return nil, err
	}
	return lostSeal{Builder: found, lost: b.lost}, nil
}

// A SEAL WHOSE ANSWER THE NETWORK LOST is sent again, and the builder answers it with
// what the first one did: the log is the job's, not lost.
func TestASealWhoseAnswerTheNetworkLostIsSentAgain(t *testing.T) {
	intact(t, func(t *testing.T) bool {
		h := newHarness(t)
		id := h.planned(t, testRef, testCommit)
		var lost atomic.Bool
		h.server.builders = losingSeals{Builders: h.server.builders, lost: &lost}
		h.builder.run = func(_ context.Context, _ builderclient.Work, out builderclient.Output) error {
			fmt.Fprint(out, "built\n")
			return nil
		}
		carried := h.carried(func() { h.ran(t, id) })
		require.True(t, lost.Load(), "the first seal's answer was lost")
		rec := h.mustRecord(t, id)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, rec.status())
		if !carried {
			return false
		}
		require.Contains(t, h.assets.content(t, rec.Logs[stamp(1)]), "built\n")
		return true
	})
}
