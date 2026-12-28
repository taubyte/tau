package rpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"
)

// failing answers q once it has failed with each of its errors, in turn.
type failing struct {
	errs  []error
	asked int
}

func (f *failing) Get(_ context.Context, q string) (string, error) {
	f.asked++
	if f.asked <= len(f.errs) {
		return "", f.errs[f.asked-1]
	}
	return q, nil
}

var quickly = Retry{First: time.Millisecond, Max: time.Millisecond, For: 5 * time.Second}

func TestAReadIsAskedAgainWhileItBroughtNoAnswer(t *testing.T) {
	answer := errors.New("stream reset")
	g := &failing{errs: []error{
		lost{answer},
		unreached{answer},
		connect.NewError(connect.CodeUnavailable, errors.New("electing")),
	}}
	got, err := Read(t.Context(), quickly, Reads{}, g, "name")
	require.NoError(t, err)
	require.Equal(t, "name", got)
	require.Equal(t, 4, g.asked)
}

func TestAReadIsNotAskedAgainAfterAnAnswer(t *testing.T) {
	refused := connect.NewError(connect.CodeNotFound, errors.New("no such name"))
	g := &failing{errs: []error{refused}}
	_, err := Read(t.Context(), quickly, Reads{}, g, "name")
	require.ErrorIs(t, err, refused)
	require.Equal(t, 1, g.asked)
}

func TestAReadWithSomewhereElseToGoIsAskedAgainOnlyAfterALostAnswer(t *testing.T) {
	answer := errors.New("stream reset")
	g := &failing{errs: []error{lost{answer}}}
	got, err := Read(t.Context(), quickly, LostReads{}, g, "name")
	require.NoError(t, err)
	require.Equal(t, "name", got)
	require.Equal(t, 2, g.asked)

	out := unreached{answer}
	g = &failing{errs: []error{out}}
	_, err = Read(t.Context(), quickly, LostReads{}, g, "name")
	require.ErrorIs(t, err, out)
	require.Equal(t, 1, g.asked, "a service out of reach was waited for")

	busy := connect.NewError(connect.CodeUnavailable, errors.New("electing"))
	g = &failing{errs: []error{busy}}
	_, err = Read(t.Context(), quickly, LostReads{}, g, "name")
	require.ErrorIs(t, err, busy)
	require.Equal(t, 1, g.asked)
}
