package peer

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	exchange "github.com/ipfs/boxo/exchange"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
)

var errClosed = errors.New("exchange closed")

// arrival is a block an attempt brings, after a pause.
type arrival struct {
	after time.Duration
	b     blocks.Block
}

// play is what one GetBlocks brings: its arrivals, then nothing more until it is
// stopped, or, closed, an end at once.
type play struct {
	arrivals []arrival
	closed   bool
}

// scripted is an exchange whose GetBlocks plays its script, one play an attempt, and
// keeps what each attempt asked and when.
type scripted struct {
	mu       sync.Mutex
	plays    []play
	failFrom int
	start    time.Time
	asked    [][]cid.Cid
	at       []time.Duration
	sessions int
}

func newScripted(plays ...play) *scripted {
	return &scripted{plays: plays, failFrom: -1, start: time.Now()}
}

func (s *scripted) GetBlocks(ctx context.Context, ks []cid.Cid) (<-chan blocks.Block, error) {
	s.mu.Lock()
	i := len(s.asked)
	if s.failFrom >= 0 && i >= s.failFrom {
		s.mu.Unlock()
		return nil, errClosed
	}
	s.asked = append(s.asked, ks)
	s.at = append(s.at, time.Since(s.start))
	var p play
	if i < len(s.plays) {
		p = s.plays[i]
	}
	s.mu.Unlock()
	ch := make(chan blocks.Block)
	go func() {
		defer close(ch)
		for _, a := range p.arrivals {
			select {
			case <-time.After(a.after):
			case <-ctx.Done():
				return
			}
			select {
			case ch <- a.b:
			case <-ctx.Done():
				return
			}
		}
		if !p.closed {
			<-ctx.Done()
		}
	}()
	return ch, nil
}

func (s *scripted) GetBlock(ctx context.Context, c cid.Cid) (blocks.Block, error) {
	ch, err := s.GetBlocks(ctx, []cid.Cid{c})
	if err != nil {
		return nil, err
	}
	b, ok := <-ch
	if !ok {
		return nil, ctx.Err()
	}
	return b, nil
}

func (s *scripted) NotifyNewBlocks(context.Context, ...blocks.Block) error { return nil }
func (s *scripted) Close() error                                           { return nil }

func (s *scripted) NewSession(context.Context) exchange.Fetcher {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions++
	return s
}

func named(t *testing.T, data string) blocks.Block {
	t.Helper()
	return blocks.NewBlock([]byte(data))
}

func all(ch <-chan blocks.Block) []blocks.Block {
	var out []blocks.Block
	for b := range ch {
		out = append(out, b)
	}
	return out
}

func cidsOf(bs ...blocks.Block) []cid.Cid {
	out := make([]cid.Cid, len(bs))
	for i, b := range bs {
		out[i] = b.Cid()
	}
	return out
}

func TestAFetchThatStallsAsksAgainForOnlyWhatItLacks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c := named(t, "a"), named(t, "b"), named(t, "c")
		s := newScripted(play{arrivals: []arrival{{b: a}}}, play{arrivals: []arrival{{b: b}, {b: c}}})
		ch, err := askedAgain{s}.GetBlocks(t.Context(), cidsOf(a, b, c))
		require.NoError(t, err)
		require.Equal(t, []blocks.Block{a, b, c}, all(ch))
		require.Equal(t, [][]cid.Cid{cidsOf(a, b, c), cidsOf(b, c)}, s.asked)
		require.Equal(t, []time.Duration{0, askAgainAfter}, s.at, "asked again once a block had not come for the wait")
		require.Equal(t, 1, s.sessions, "asked again in a session of its own")
	})
}

func TestAFetchWhoseBlocksKeepComingIsNotAskedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b, c := named(t, "a"), named(t, "b"), named(t, "c")
		slow := askAgainAfter * 9 / 10
		s := newScripted(play{arrivals: []arrival{{slow, a}, {slow, b}, {slow, c}}})
		ch, err := askedAgain{s}.GetBlocks(t.Context(), cidsOf(a, b, c))
		require.NoError(t, err)
		require.Equal(t, []blocks.Block{a, b, c}, all(ch))
		require.Len(t, s.asked, 1)
	})
}

func TestEachWaitIsTwiceTheLastToAtMostItsCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := named(t, "a")
		s := newScripted()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		ch, err := askedAgain{s}.GetBlocks(ctx, cidsOf(a))
		require.NoError(t, err)
		require.Empty(t, all(ch))
		var waits []time.Duration
		for i := 1; i < len(s.at); i++ {
			waits = append(waits, s.at[i]-s.at[i-1])
		}
		require.Equal(t, []time.Duration{1, 2, 4, 8, 16, 16}, divided(waits[:6], askAgainAfter))
		require.Equal(t, askAgainAtMost, waits[len(waits)-1])
	})
}

func divided(ds []time.Duration, by time.Duration) []time.Duration {
	out := make([]time.Duration, len(ds))
	for i, d := range ds {
		out[i] = d / by
	}
	return out
}

func TestAnAttemptThatEndsEarlyIsAskedAgainOnlyAfterTheWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := named(t, "a")
		s := newScripted(play{closed: true}, play{arrivals: []arrival{{b: a}}})
		got, err := askedAgain{s}.GetBlock(t.Context(), a.Cid())
		require.NoError(t, err)
		require.Equal(t, a, got)
		require.Equal(t, []time.Duration{0, askAgainAfter}, s.at)
	})
}

func TestASessionAsksFirstInItselfAndAgainInSessionsOfTheirOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := named(t, "a")
		s := newScripted(play{}, play{}, play{arrivals: []arrival{{b: a}}})
		f := askedAgain{s}.NewSession(t.Context())
		require.Equal(t, 1, s.sessions)
		got, err := f.GetBlock(t.Context(), a.Cid())
		require.NoError(t, err)
		require.Equal(t, a, got)
		require.Equal(t, 3, s.sessions, "the session it made, then one for each time it asked again")
	})
}

func TestAFetchThatCannotStartSaysWhy(t *testing.T) {
	s := newScripted()
	s.failFrom = 0
	_, err := askedAgain{s}.GetBlock(t.Context(), named(t, "a").Cid())
	require.ErrorIs(t, err, errClosed)
	_, err = askedAgain{s}.GetBlocks(t.Context(), cidsOf(named(t, "a")))
	require.ErrorIs(t, err, errClosed)
}

func TestAFetchThatCannotAskAgainEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScripted()
		s.failFrom = 1
		_, err := askedAgain{s}.GetBlock(t.Context(), named(t, "a").Cid())
		require.ErrorIs(t, err, errFetchEnded)
	})
}

func TestAFetchWhoseCallEndsGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScripted()
		ctx, cancel := context.WithTimeout(t.Context(), 3*askAgainAfter)
		defer cancel()
		_, err := askedAgain{s}.GetBlock(ctx, named(t, "a").Cid())
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

func TestABlockIsMatchedByItsHashAndSentOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, stray := named(t, "a"), named(t, "stray")
		v1, err := blocks.NewBlockWithCid(a.RawData(), cid.NewCidV1(cid.Raw, a.Cid().Hash()))
		require.NoError(t, err)
		s := newScripted(play{arrivals: []arrival{{b: stray}, {b: v1}, {b: v1}}})
		ch, err := askedAgain{s}.GetBlocks(t.Context(), []cid.Cid{a.Cid(), a.Cid()})
		require.NoError(t, err)
		require.Equal(t, []blocks.Block{v1}, all(ch))
		require.Equal(t, [][]cid.Cid{{a.Cid(), a.Cid()}}, s.asked)
	})
}

func TestAFetchNobodyReadsEndsWithItsCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := named(t, "a"), named(t, "b")
		s := newScripted(play{arrivals: []arrival{{b: a}, {b: b}}})
		ctx, cancel := context.WithCancel(t.Context())
		ch, err := askedAgain{s}.GetBlocks(ctx, cidsOf(a, b))
		require.NoError(t, err)
		synctest.Wait()
		cancel()
		for range ch {
		}
	})
}

func TestAFetchOfNothingEndsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScripted(play{closed: true})
		ch, err := askedAgain{s}.GetBlocks(t.Context(), nil)
		require.NoError(t, err)
		require.Empty(t, all(ch))
		require.Equal(t, []time.Duration{0}, s.at)
	})
}
