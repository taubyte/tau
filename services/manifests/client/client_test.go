package client

import (
	"errors"
	"fmt"
	"testing"

	"connectrpc.com/connect"

	"github.com/stretchr/testify/require"
)

// sent is a sentinel and the status manifests sends it as.
type sent struct {
	code     connect.Code
	sentinel error
}

func TestEverySentinelIsReadBackFromTheStatusItWasSentAs(t *testing.T) {
	for _, s := range []sent{
		{connect.CodeNotFound, ErrNotPublished},
		{connect.CodeNotFound, ErrNoObject},
		{connect.CodeNotFound, ErrNoHost},
		{connect.CodeNotFound, ErrNoView},
		{connect.CodeAlreadyExists, ErrHostClaimed},
		{connect.CodeFailedPrecondition, ErrStaleRevision},
		{connect.CodeDataLoss, ErrMalformedPointer},
		{connect.CodeInvalidArgument, ErrNoProject},
		{connect.CodeInvalidArgument, ErrNoEnvironment},
		{connect.CodeInvalidArgument, ErrEmptyObject},
		{connect.CodeInvalidArgument, ErrSeparator},
		{connect.CodeInvalidArgument, ErrNoDestination},
		{connect.CodeInvalidArgument, ErrNoBuild},
	} {
		err := unwire(connect.NewError(s.code, fmt.Errorf("%w: shop/prod", s.sentinel)))
		require.ErrorIs(t, err, s.sentinel)
		require.ErrorContains(t, err, "shop/prod")
	}
}

func TestAStatusThatMatchesNoSentinelIsLeftAlone(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeNotFound, connect.CodeInvalidArgument} {
		err := unwire(connect.NewError(code, errors.New("something this package never wrote")))

		var cerr *connect.Error
		require.ErrorAs(t, err, &cerr)
		require.Equal(t, code, cerr.Code())
	}

	// And something that is not a connect error at all — a dial that never
	// reached a server — passes through untouched.
	plain := errors.New("no route to peer")
	require.Equal(t, plain, unwire(plain))
}
