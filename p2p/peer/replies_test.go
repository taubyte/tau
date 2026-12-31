package peer

import (
	"context"
	"errors"
	"testing"

	bsmsg "github.com/ipfs/boxo/bitswap/message"
	bsnetwork "github.com/ipfs/boxo/bitswap/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
)

var errStreamReset = errors.New("stream reset")

// flaky is a bitswap network whose first fails sends fail.
type flaky struct {
	bsnetwork.BitSwapNetwork
	fails int
	sent  int
}

func (f *flaky) SendMessage(context.Context, peercore.ID, bsmsg.BitSwapMessage) error {
	f.sent++
	if f.sent <= f.fails {
		return errStreamReset
	}
	return nil
}

func TestAReplyIsSentAgainUntilItGoesThrough(t *testing.T) {
	f := &flaky{fails: replyTries - 1}
	require.NoError(t, repliesSentAgain{f}.SendMessage(t.Context(), "", bsmsg.New(false)))
	require.Equal(t, replyTries, f.sent)
}

func TestAReplyThatNeverGoesThroughIsSentOnlySoOften(t *testing.T) {
	f := &flaky{fails: replyTries + 5}
	require.ErrorIs(t, repliesSentAgain{f}.SendMessage(t.Context(), "", bsmsg.New(false)), errStreamReset)
	require.Equal(t, replyTries, f.sent)
}

func TestAReplyIsNotSentAgainOnceItsAskerIsGone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := &flaky{fails: replyTries}
	require.ErrorIs(t, repliesSentAgain{f}.SendMessage(ctx, "", bsmsg.New(false)), errStreamReset)
	require.Equal(t, 1, f.sent)
}
