package peer

import (
	"context"
	"errors"
	"time"

	exchange "github.com/ipfs/boxo/exchange"
	blocks "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
)

// Bitswap asks a peer again for a block it wants only when it rebroadcasts its wants,
// half a minute after a want, or the block sent back, was lost on the way. A fetch
// that has had no block back for askAgainAfter asks again in a session of its own,
// for what it still lacks, and waits twice as long each time it has to, to at most
// askAgainAtMost. A block that arrives resets the wait, so a fetch that is only slow
// is never asked again while its blocks keep coming.
const (
	askAgainAfter  = time.Second
	askAgainAtMost = 16 * time.Second
)

var errFetchEnded = errors.New("peer: the fetch ended without the block")

// askedAgain is the node's exchange, every fetch through it asking again what it has
// waited too long for.
type askedAgain struct {
	exchange.SessionExchange
}

func (a askedAgain) GetBlock(ctx context.Context, c cid.Cid) (blocks.Block, error) {
	return askingAgain{first: a.SessionExchange, more: a.SessionExchange}.GetBlock(ctx, c)
}

func (a askedAgain) GetBlocks(ctx context.Context, ks []cid.Cid) (<-chan blocks.Block, error) {
	return askingAgain{first: a.SessionExchange, more: a.SessionExchange}.GetBlocks(ctx, ks)
}

// NewSession asks first in the session it makes, and again in sessions of their own.
func (a askedAgain) NewSession(ctx context.Context) exchange.Fetcher {
	return askingAgain{first: a.SessionExchange.NewSession(ctx), more: a.SessionExchange}
}

// sessions makes the session a fetch asks again in.
type sessions interface {
	NewSession(context.Context) exchange.Fetcher
}

// askingAgain asks first, then in a new session of more each time it asks again.
type askingAgain struct {
	first exchange.Fetcher
	more  sessions
}

func (a askingAgain) GetBlock(ctx context.Context, c cid.Cid) (blocks.Block, error) {
	ch, err := a.GetBlocks(ctx, []cid.Cid{c})
	if err != nil {
		return nil, err
	}
	if b, ok := <-ch; ok {
		return b, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errFetchEnded
}

// GetBlocks sends each block once, in the order it arrives. Blocks are matched by
// their multihash, as bitswap matches them.
func (a askingAgain) GetBlocks(ctx context.Context, ks []cid.Cid) (<-chan blocks.Block, error) {
	call, end := context.WithCancel(ctx)
	attempt, stop := context.WithCancel(call)
	ch, err := a.first.GetBlocks(attempt, ks)
	if err != nil {
		stop()
		end()
		return nil, err
	}
	f := fetch{ask: a, call: call, left: make(map[string]struct{}, len(ks)), out: make(chan blocks.Block)}
	for _, k := range ks {
		if _, dup := f.left[string(k.Hash())]; !dup {
			f.left[string(k.Hash())] = struct{}{}
			f.order = append(f.order, k)
		}
	}
	go func() {
		defer end()
		defer close(f.out)
		f.run(ch, stop)
	}()
	return f.out, nil
}

// fetch is one GetBlocks: what it still lacks, in the order it was asked for.
type fetch struct {
	ask   askingAgain
	call  context.Context
	left  map[string]struct{}
	order []cid.Cid
	out   chan blocks.Block
}

// run asks again while an attempt stalls with blocks left. A stalled attempt is
// stopped before the next asks, so its wants are cancelled and the new ones are sent
// afresh.
func (f *fetch) run(ch <-chan blocks.Block, stop context.CancelFunc) {
	wait := askAgainAfter
	again := len(f.left) > 0 && f.attempt(ch, wait)
	stop()
	for again {
		wait = min(2*wait, askAgainAtMost)
		again = f.askAgain(wait)
	}
}

// askAgain asks for what is left in a new session, and reports whether that stalled
// too.
func (f *fetch) askAgain(wait time.Duration) bool {
	attempt, stop := context.WithCancel(f.call)
	defer stop()
	ch, err := f.ask.more.NewSession(f.call).GetBlocks(attempt, f.lacking())
	if err != nil {
		return false
	}
	return f.attempt(ch, wait)
}

// attempt passes on what ch brings until nothing is left, the call ends, or no block
// has come for wait. It reports whether to ask again.
func (f *fetch) attempt(ch <-chan blocks.Block, wait time.Duration) bool {
	stalled := time.NewTimer(wait)
	defer stalled.Stop()
	for {
		select {
		case b, ok := <-ch:
			if !ok {
				select {
				case <-stalled.C:
					return true
				case <-f.call.Done():
					return false
				}
			}
			if _, wanted := f.left[string(b.Cid().Hash())]; !wanted {
				continue
			}
			delete(f.left, string(b.Cid().Hash()))
			select {
			case f.out <- b:
			case <-f.call.Done():
				return false
			}
			if len(f.left) == 0 {
				return false
			}
			stalled.Reset(wait)
		case <-stalled.C:
			return true
		case <-f.call.Done():
			return false
		}
	}
}

func (f *fetch) lacking() []cid.Cid {
	out := make([]cid.Cid, 0, len(f.left))
	for _, k := range f.order {
		if _, ok := f.left[string(k.Hash())]; ok {
			out = append(out, k)
		}
	}
	return out
}
