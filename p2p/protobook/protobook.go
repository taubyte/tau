// Package protobook keeps a host's book of what its peers serve true where
// identify leaves it stale.
//
// identify writes a peer's protocols into the peerstore from each message the peer
// sends: the answer on a new connection, and a push each time the peer's protocols
// change. It reads the list, works out what changed and writes the message's list in
// its place, two messages from one peer at once, so the one that lands last stays
// even when it is the older. A peer that began to serve is then left listed as it was
// before, and nothing corrects it until its protocols change again. Every reader of
// the peerstore inherits the list: discovery takes it as the peer not serving.
//
// A Keeper checks each message against the book and against the peer's message
// before it. A protocol they disagree on is asked of the peer, over the connection
// the message came on: a stream negotiated for it, then reset. The answer goes in
// the book, and a change is announced as identify announces one, with
// EvtPeerProtocolsUpdated.
//
// Identify runs once on a connection. One it failed on leaves a peer heard of on no
// other connection with no more in the book than a stream negotiated with it since
// put there, for as long as the connection lives, so gossip,
// routing and discovery, which go by the book, pass the peer by. A Keeper connects
// to such a peer again, so identify runs on a new connection: soon after the first
// failure, and twice as long after each failure that follows, up to reconnectMax.
//
// A peer tells a change of what it serves once, in a push, and identify takes no
// more than a burst of pushes from one subnet. A push lost or dropped leaves the
// peer listed as it was, with nothing failed on this side. A Keeper asks each
// connected peer for its identify message again and checks it as it checks a push:
// recheckFirst after a message that changed what the peer named, and twice as long
// after each one that changed nothing, up to recheckMax.
package protobook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/event"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/host/eventbus"
	"github.com/libp2p/go-libp2p/p2p/protocol/identify"
	pb "github.com/libp2p/go-libp2p/p2p/protocol/identify/pb"
	"github.com/libp2p/go-msgio/pbio"
	msmux "github.com/multiformats/go-multistream"
)

const (
	// askTimeout bounds one negotiation. It is libp2p's own negotiation timeout.
	askTimeout = 10 * time.Second

	// retryInterval is how long an ask that got no answer waits to ask again.
	retryInterval = time.Second

	// eventBuffer is slack for a burst of messages: libp2p blocks an emitter whose
	// subscriber is behind.
	eventBuffer = 128

	// A peer identify failed on is connected again after reconnectFirst, and after
	// twice as long as the last time each time it fails again, up to reconnectMax.
	reconnectFirst = 50 * time.Millisecond
	reconnectMax   = 5 * time.Second

	// A connected peer is asked for its identify message again recheckFirst after a
	// message that changed what it named, and after twice as long as the last time
	// each time it changed nothing, up to recheckMax.
	recheckFirst = 500 * time.Millisecond
	recheckMax   = 30 * time.Second

	// identifySize and identifyParts are identify's own bounds on a message.
	identifySize  = 8 << 10
	identifyParts = 10
)

// Keeper holds a host's book to what its peers answer.
type Keeper struct {
	host    host.Host
	updated event.Emitter
	timeout time.Duration
	retry   time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	// heard is what each connected peer's last message named, and pause how long the
	// loop waits before it connects again to a peer identify failed on. Both are the
	// loop's own.
	heard map[peer.ID][]protocol.ID
	pause map[peer.ID]time.Duration
	// recheck is when each connected peer is asked for its message again, also the
	// loop's own. due and reheard carry a recheck's turn and its answer to the loop.
	recheck map[peer.ID]*recheck
	due     chan peer.ID
	reheard chan reheard

	mu     sync.Mutex
	asking map[question]bool
	asks   sync.WaitGroup
}

// question is one protocol asked of one peer.
type question struct {
	peer     peer.ID
	protocol protocol.ID
}

// recheck is when a peer is asked for its identify message again.
type recheck struct {
	timer  *time.Timer
	every  time.Duration
	asking bool
}

// reheard is a peer's identify message asked again: what it named, or why nothing.
type reheard struct {
	peer peer.ID
	said []protocol.ID
	err  error
}

// Keep keeps h's book until ctx ends or the Keeper is closed.
func Keep(ctx context.Context, h host.Host) (*Keeper, error) {
	return keep(ctx, h, askTimeout, retryInterval)
}

func keep(ctx context.Context, h host.Host, timeout, retry time.Duration) (*Keeper, error) {
	sub, err := h.EventBus().Subscribe(
		[]any{
			new(event.EvtPeerIdentificationCompleted),
			new(event.EvtPeerIdentificationFailed),
			new(event.EvtPeerConnectednessChanged),
		},
		eventbus.BufSize(eventBuffer),
		eventbus.Name("p2p/protobook"),
	)
	if err != nil {
		return nil, fmt.Errorf("subscribing to identify: %w", err)
	}
	updated, err := h.EventBus().Emitter(new(event.EvtPeerProtocolsUpdated))
	if err != nil {
		sub.Close()
		return nil, fmt.Errorf("announcing protocol updates: %w", err)
	}

	k := &Keeper{
		host:    h,
		updated: updated,
		timeout: timeout,
		retry:   retry,
		done:    make(chan struct{}),
		heard:   make(map[peer.ID][]protocol.ID),
		pause:   make(map[peer.ID]time.Duration),
		recheck: make(map[peer.ID]*recheck),
		due:     make(chan peer.ID),
		reheard: make(chan reheard),
		asking:  make(map[question]bool),
	}
	k.ctx, k.cancel = context.WithCancel(ctx)
	go k.run(sub)
	return k, nil
}

// Close stops keeping the book, once every ask under way has ended.
func (k *Keeper) Close() {
	k.cancel()
	<-k.done
	k.asks.Wait()
	k.updated.Close()
}

func (k *Keeper) run(sub event.Subscription) {
	defer close(k.done)
	defer sub.Close()
	// A recheck's timer and ask end with the Keeper's context, so the loop ends it.
	defer k.cancel()
	defer func() {
		for _, r := range k.recheck {
			r.timer.Stop()
		}
	}()

	for {
		select {
		case <-k.ctx.Done():
			return
		case e, ok := <-sub.Out():
			if !ok {
				return
			}
			switch v := e.(type) {
			case event.EvtPeerIdentificationCompleted:
				delete(k.pause, v.Peer)
				k.heardFrom(v.Peer, v.Protocols)
			case event.EvtPeerIdentificationFailed:
				k.unidentified(v.Peer)
			case event.EvtPeerConnectednessChanged:
				if v.Connectedness != network.Connected {
					k.forget(v.Peer)
				}
			}
		case p := <-k.due:
			k.askAgain(p)
		case r := <-k.reheard:
			if c := k.recheck[r.peer]; c != nil {
				c.asking = false
			}
			if r.err != nil {
				k.later(r.peer, false)
				continue
			}
			// A message read just now is checked against the book alone: what the
			// peer named before it has nothing to add.
			k.check(r.peer, r.said, nil)
		}
	}
}

// forget drops what the loop holds of a peer no longer connected.
func (k *Keeper) forget(p peer.ID) {
	delete(k.heard, p)
	if r := k.recheck[p]; r != nil {
		r.timer.Stop()
		delete(k.recheck, p)
	}
}

// heardFrom checks a message identify told from p against the book and against p's
// message before it.
func (k *Keeper) heardFrom(p peer.ID, said []protocol.ID) {
	k.check(p, said, k.heard[p])
}

// check takes said as p's last message, sets when p is asked for its message again,
// and asks p about every protocol said, the book and prior disagree on.
func (k *Keeper) check(p peer.ID, said, prior []protocol.ID) {
	// A message can be told after the disconnect that ended its connection.
	if k.host.Network().Connectedness(p) != network.Connected {
		k.forget(p)
		return
	}
	before, known := k.heard[p]
	k.heard[p] = said
	k.later(p, !known || !sameSet(said, before))

	book, err := k.host.Peerstore().GetProtocols(p)
	if err != nil {
		return
	}
	for _, id := range disputed(said, book, prior) {
		k.ask(question{peer: p, protocol: id})
	}
}

// later sets when connected p is asked for its message again: recheckFirst from now
// after a change, else twice as long as the last wait, up to recheckMax.
func (k *Keeper) later(p peer.ID, changed bool) {
	if k.host.Network().Connectedness(p) != network.Connected {
		k.forget(p)
		return
	}
	r := k.recheck[p]
	if r == nil {
		r = &recheck{}
		k.recheck[p] = r
	}
	if changed || r.every == 0 {
		r.every = recheckFirst
	} else {
		r.every = min(2*r.every, recheckMax)
	}
	if r.timer != nil {
		r.timer.Stop()
	}
	r.timer = time.AfterFunc(r.every, func() {
		select {
		case k.due <- p:
		case <-k.ctx.Done():
		}
	})
}

// askAgain asks p for its identify message unless it is being asked already. It is
// called from the loop only, so no ask starts once Close is waiting on them.
func (k *Keeper) askAgain(p peer.ID) {
	r := k.recheck[p]
	if r == nil || r.asking {
		return
	}
	r.asking = true
	k.asks.Add(1)
	go func() {
		defer k.asks.Done()
		said, err := k.identify(p)
		select {
		case k.reheard <- reheard{peer: p, said: said, err: err}:
		case <-k.ctx.Done():
		}
	}()
}

// identify asks p for its identify message over the connection it has, and answers
// every protocol the message names.
func (k *Keeper) identify(p peer.ID) ([]protocol.ID, error) {
	ctx, cancel := context.WithTimeout(network.WithNoDial(k.ctx, "protobook asks a connected peer"), k.timeout)
	defer cancel()

	s, err := k.host.Network().NewStream(ctx, p)
	if err != nil {
		return nil, err
	}
	defer s.Reset()
	stop := context.AfterFunc(ctx, func() { s.Reset() })
	defer stop()

	if err := msmux.SelectProtoOrFail(identify.ID, s); err != nil {
		return nil, err
	}
	r := pbio.NewDelimitedReader(s, identifySize)
	var said []protocol.ID
	for range identifyParts {
		var m pb.Identify
		if err := r.ReadMsg(&m); errors.Is(err, io.EOF) {
			return said, nil
		} else if err != nil {
			return nil, err
		}
		for _, id := range m.GetProtocols() {
			if !slices.Contains(said, protocol.ID(id)) {
				said = append(said, protocol.ID(id))
			}
		}
	}
	return nil, errors.New("protobook: an identify message in too many parts")
}

// sameSet reports whether a and b name the same protocols.
func sameSet(a, b []protocol.ID) bool {
	for _, id := range a {
		if !slices.Contains(b, id) {
			return false
		}
	}
	for _, id := range b {
		if !slices.Contains(a, id) {
			return false
		}
	}
	return true
}

// unidentified connects to p again, after a pause, if identify failed on its
// connection and told the book nothing of it. It is called from the loop only.
func (k *Keeper) unidentified(p peer.ID) {
	if !k.unknown(p) {
		return
	}
	pause, failed := k.pause[p]
	if !failed {
		pause = reconnectFirst
	}
	k.pause[p] = min(2*pause, reconnectMax)
	k.asks.Add(1)
	go func() {
		defer k.asks.Done()
		select {
		case <-time.After(pause):
		case <-k.ctx.Done():
			return
		}
		if k.unknown(p) {
			k.reconnect(p)
		}
	}()
}

// unknown reports whether p is connected and identify told the book nothing of it.
// Every peer serves identify, so a book without it holds only what a stream
// negotiated with p since, which says nothing of the rest.
func (k *Keeper) unknown(p peer.ID) bool {
	if k.host.Network().Connectedness(p) != network.Connected {
		return false
	}
	book, err := k.host.Peerstore().GetProtocols(p)
	return err == nil && !slices.Contains(book, identify.ID)
}

// reconnect closes p's connections and connects to it again, where the book has it
// and where its connections reached it. One that fails leaves p for whoever needs
// it to dial.
func (k *Keeper) reconnect(p peer.ID) {
	at := k.host.Peerstore().PeerInfo(p)
	for _, c := range k.host.Network().ConnsToPeer(p) {
		if a := c.RemoteMultiaddr(); !slices.ContainsFunc(at.Addrs, a.Equal) {
			at.Addrs = append(at.Addrs, a)
		}
	}
	k.host.Network().ClosePeer(p)
	ctx, cancel := context.WithTimeout(k.ctx, k.timeout)
	defer cancel()
	k.host.Connect(ctx, at)
}

// disputed is every protocol a message, the book and the message before it do not
// agree on: in the message and not the book or the other way round, or named
// before and not now.
func disputed(said, book, before []protocol.ID) []protocol.ID {
	var out []protocol.ID
	note := func(id protocol.ID) {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	for _, id := range said {
		if !slices.Contains(book, id) {
			note(id)
		}
	}
	for _, ids := range [][]protocol.ID{book, before} {
		for _, id := range ids {
			if !slices.Contains(said, id) {
				note(id)
			}
		}
	}
	return out
}

// ask asks q unless it is being asked already. It is called from the loop only, so
// no ask starts once Close is waiting on them.
func (k *Keeper) ask(q question) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.asking[q] {
		return
	}
	k.asking[q] = true
	k.asks.Add(1)

	go func() {
		defer k.asks.Done()
		serves, answered := k.answer(q)
		k.mu.Lock()
		delete(k.asking, q)
		k.mu.Unlock()
		if answered {
			k.record(q, serves)
		}
	}()
}

// answer asks the peer whether it serves the protocol, again each retry interval
// while it stays connected and has not answered. answered is false when the peer
// went away or the Keeper closed first.
func (k *Keeper) answer(q question) (serves, answered bool) {
	for {
		serves, err := k.negotiate(q)
		if err == nil {
			return serves, true
		}
		if k.host.Network().Connectedness(q.peer) != network.Connected {
			return false, false
		}
		select {
		case <-time.After(k.retry):
		case <-k.ctx.Done():
			return false, false
		}
	}
}

// negotiate opens a stream to the peer over the connection it has and negotiates the
// protocol on it. The stream is the network's, not the host's: the host takes the
// book's word for a protocol the book lists and negotiates nothing.
func (k *Keeper) negotiate(q question) (bool, error) {
	ctx, cancel := context.WithTimeout(network.WithNoDial(k.ctx, "protobook asks a connected peer"), k.timeout)
	defer cancel()

	s, err := k.host.Network().NewStream(ctx, q.peer)
	if err != nil {
		return false, err
	}
	defer s.Reset()
	// A negotiation reads until the peer answers, so it ends with the context.
	stop := context.AfterFunc(ctx, func() { s.Reset() })
	defer stop()

	err = msmux.SelectProtoOrFail(q.protocol, s)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, msmux.ErrNotSupported[protocol.ID]{}):
		return false, nil
	}
	return false, err
}

// record writes the peer's answer into the book, and announces it when the book
// said otherwise.
func (k *Keeper) record(q question, serves bool) {
	book, err := k.host.Peerstore().GetProtocols(q.peer)
	if err != nil {
		return
	}
	listed := slices.Contains(book, q.protocol)
	switch {
	case serves && !listed:
		if err := k.host.Peerstore().AddProtocols(q.peer, q.protocol); err != nil {
			return
		}
		k.updated.Emit(event.EvtPeerProtocolsUpdated{Peer: q.peer, Added: []protocol.ID{q.protocol}})
	case !serves && listed:
		if err := k.host.Peerstore().RemoveProtocols(q.peer, q.protocol); err != nil {
			return
		}
		k.updated.Emit(event.EvtPeerProtocolsUpdated{Peer: q.peer, Removed: []protocol.ID{q.protocol}})
	}
}
