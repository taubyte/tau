// Package rpctest loses a call's answer on its way back, the way a stream that breaks
// after a service answered loses it, for a test to show what its callers do then.
package rpctest

import (
	"context"
	"encoding/binary"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	taupeer "github.com/taubyte/tau/p2p/peer"
)

// Losing is a host whose streams on one protocol lose answers when told to: the
// stream hands on what it reads up to the end of the answer's headers, or up to their
// start, then resets. The caller has the answer begun and never finished, or never
// begun, after the service ran the call.
type Losing struct {
	host.Host
	id   protocol.ID
	mu   sync.Mutex
	due  []cut
	lost atomic.Int32
}

// cut is where an answer due to be lost breaks off.
type cut int

const (
	afterHeaders cut = iota
	beforeHeaders
)

// Lose is h with its streams on id losing answers when told to.
func Lose(h host.Host, id protocol.ID) *Losing { return &Losing{Host: h, id: id} }

// Next has the next answer any of l's streams read lost after its headers, after the
// ones already told.
func (l *Losing) Next() { l.tell(afterHeaders) }

// NextBeforeHeaders has the next answer any of l's streams read lost before its
// headers, after the ones already told.
func (l *Losing) NextBeforeHeaders() { l.tell(beforeHeaders) }

func (l *Losing) tell(c cut) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.due = append(l.due, c)
}

// Lost is how many answers l has lost.
func (l *Losing) Lost() int { return int(l.lost.Load()) }

// NewStream is the host's stream, losing answers when told to if it is on l's protocol.
func (l *Losing) NewStream(ctx context.Context, p peer.ID, pids ...protocol.ID) (network.Stream, error) {
	s, err := l.Host.NewStream(ctx, p, pids...)
	if err != nil || !slices.Contains(pids, l.id) {
		return s, err
	}
	return &losing{Stream: s, from: l}, nil
}

// take is where the next answer to lose breaks off, if one is due.
func (l *Losing) take() (cut, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.due) == 0 {
		return 0, false
	}
	c := l.due[0]
	l.due = l.due[1:]
	l.lost.Add(1)
	return c, true
}

// node is a node reaching others through a host that loses answers.
type node struct {
	taupeer.Node
	h *Losing
}

func (n node) Host() host.Host { return n.h }

// LoseOn is n reaching other nodes through a host whose streams on id lose answers
// when the Losing it answers with is told to.
func LoseOn(n taupeer.Node, id protocol.ID) (taupeer.Node, *Losing) {
	h := Lose(n.Host(), id)
	return node{Node: n, h: h}, h
}

// frameHeader is the length of an HTTP/2 frame's header, and headers the type of the
// frame that begins an answer.
const (
	frameHeader = 9
	headers     = 0x1
)

// losing is one stream of a Losing host. It hands on only whole HTTP/2 frames, so it
// can stop at the end of one.
type losing struct {
	network.Stream
	from *Losing

	buf  []byte
	in   []byte
	out  int
	cut  bool
	gone bool
	err  error
}

func (s *losing) Read(b []byte) (int, error) {
	for {
		if s.out > 0 {
			n := copy(b, s.in[:s.out])
			s.in, s.out = s.in[n:], s.out-n
			s.end()
			return n, nil
		}
		s.end()
		if s.gone {
			return 0, network.ErrReset
		}
		if s.err != nil {
			return 0, s.err
		}
		if s.buf == nil {
			s.buf = make([]byte, 32<<10)
		}
		n, err := s.Stream.Read(s.buf)
		s.in, s.err = append(s.in, s.buf[:n]...), err
		s.frames()
	}
}

// end resets the stream once everything before a cut has been handed on.
func (s *losing) end() {
	if s.out == 0 && s.cut && !s.gone {
		s.gone = true
		s.Stream.Reset()
	}
}

// frames counts the whole frames read as ready to hand on, stopping after an answer's
// headers, or before them, when one is due to be lost.
func (s *losing) frames() {
	for len(s.in)-s.out >= frameHeader {
		h := s.in[s.out:]
		length := int(h[0])<<16 | int(h[1])<<8 | int(h[2])
		end := s.out + frameHeader + length
		if end > len(s.in) {
			return
		}
		stream := binary.BigEndian.Uint32(h[5:9]) & 0x7fffffff
		if h[3] == headers && stream != 0 {
			if c, due := s.from.take(); due {
				if c == afterHeaders {
					s.out = end
				}
				s.cut = true
				return
			}
		}
		s.out = end
	}
}
