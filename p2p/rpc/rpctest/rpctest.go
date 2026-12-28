// Package rpctest is how a test calls a service as its callers do: what the contract
// says to send again, it sends again, and nothing else.
package rpctest

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/taubyte/tau/p2p/rpc"
)

// SendAgain reports whether err is an answer the contract says to send again: the
// call was Unavailable, or it never reached the service.
func SendAgain(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnavailable || rpc.Unreached(err)
}

// Again is call's first answer that is not one to send again. It sends call again,
// pausing as a node's clients do, while SendAgain says to, and once the retry runs
// out it is the last answer.
func Again[T any](t testing.TB, call func() (T, error)) (T, error) {
	var (
		v   T
		err error
	)
	rpc.Retry{}.Do(t.Context(), func() error {
		v, err = call()
		if SendAgain(err) {
			return err
		}
		return nil
	})
	return v, err
}

// Sent is Again for a call that answers nothing but its error.
func Sent(t testing.TB, call func() error) error {
	_, err := Again(t, func() (bool, error) { return true, call() })
	return err
}
