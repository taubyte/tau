// Package rpctest loses a call's answer on its way back, the way a stream that breaks
// after a service answered loses it, for a test to show what its callers do then.
package rpctest

import (
	"context"
	"encoding/binary"
	"slices"
	"sync/atomic"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	taupeer "github.com/taubyte/tau/p2p/peer"
)

// Losing is a host whose streams on one protocol lose answers when told to: the
// stream hands on what it reads up to the end of the answer's headers, then resets.
// The caller has the answer begun and never finished, after the service ran the call.
type Losing struct {
	host.Host
	id    protocol.ID
	armed atomic.Int32
	lost  atomic.Int32
}

// Lose is h with its streams on id losing answers when told to.
func Lose(h host.Host, id protocol.ID) *Losing { return &Losing{Host: h, id: id} }

// Next has the next answer any of l's streams read lost, after the ones already told.
func (l *Losing) Next() { l.armed.Add(1) }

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

// take is one answer to lose, if one is due.
func (l *Losing) take() bool {
	for {
		n := l.armed.Load()
		if n <= 0 {
			return false
		}
		if l.armed.CompareAndSwap(n, n-1) {
			l.lost.Add(1)
			return true
		}
	}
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
			if s.out == 0 && s.cut {
				s.gone = true
				s.Stream.Reset()
			}
			return n, nil
		}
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

// frames counts the whole frames read as ready to hand on, stopping after an answer's
// headers when one is due to be lost.
func (s *losing) frames() {
	for len(s.in)-s.out >= frameHeader {
		h := s.in[s.out:]
		length := int(h[0])<<16 | int(h[1])<<8 | int(h[2])
		end := s.out + frameHeader + length
		if end > len(s.in) {
			return
		}
		s.out = end
		stream := binary.BigEndian.Uint32(h[5:9]) & 0x7fffffff
		if h[3] == headers && stream != 0 && s.from.take() {
			s.cut = true
			return
		}
	}
}
