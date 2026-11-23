// Package splice carries bytes between two connections until both directions are
// finished. Taking the first EOF as the end would cut off the answer a query protocol
// is waiting for, with no error anywhere.
package splice

import (
	"io"
	"net"
	"sync"
)

// Both copies a to b and b to a, and returns when both directions have ended. A
// half-close is not a close: a client done sending and waiting for its answer is the
// ordinary shape of a query.
func Both(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)

	half := func(dst, src net.Conn) {
		defer wg.Done()
		io.Copy(dst, src)
		DoneWriting(dst)
	}

	go half(a, b)
	go half(b, a)
	wg.Wait()
}

// DoneWriting tells the far end that this direction is finished, falling back to a
// full close only when the connection cannot half-close.
func DoneWriting(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		if cw.CloseWrite() == nil {
			return
		}
	}
	c.Close()
}
