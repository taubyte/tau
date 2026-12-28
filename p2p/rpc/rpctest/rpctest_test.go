package rpctest

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
)

// answers is a call answering each of its errors in turn, then nil.
type answers struct {
	errs  []error
	calls int
}

func (a *answers) call() (int, error) {
	a.calls++
	if a.calls <= len(a.errs) {
		return 0, a.errs[a.calls-1]
	}
	return a.calls, nil
}

func TestAnUnavailableCallIsSentAgainUntilItAnswersOtherwise(t *testing.T) {
	unavailable := connect.NewError(connect.CodeUnavailable, errors.New("stream reset"))
	a := &answers{errs: []error{unavailable, unavailable}}
	v, err := Again(t, a.call)
	require.NoError(t, err)
	require.Equal(t, 3, v)
	require.Equal(t, 3, a.calls)
}

func TestNoOtherAnswerIsSentAgain(t *testing.T) {
	for _, refused := range []error{
		connect.NewError(connect.CodeInternal, errors.New("broke")),
		connect.NewError(connect.CodeNotFound, errors.New("absent")),
		errors.New("plain"),
	} {
		a := &answers{errs: []error{refused}}
		_, err := Again(t, a.call)
		require.ErrorIs(t, err, refused)
		require.Equal(t, 1, a.calls)
	}
}

func TestSentIsAgainForACallWithOnlyAnError(t *testing.T) {
	a := &answers{errs: []error{connect.NewError(connect.CodeUnavailable, errors.New("cut"))}}
	require.NoError(t, Sent(t, func() error {
		_, err := a.call()
		return err
	}))
	require.Equal(t, 2, a.calls)
	require.False(t, SendAgain(nil))
}
