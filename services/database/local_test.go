package database

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/services/cm/settings"
)

// local builds a service without starting a listener, because the whole point
// of this surface is that nothing is dialled.
func local(t *testing.T, opts ...option) *server {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	host, err := mn.GenPeer()
	require.NoError(t, err)

	registry := database.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	s, err := build(host, append([]option{
		withEngines(registry),
		withRegister(&published{revision: 1, object: compiled()}),
	}, opts...)...)
	require.NoError(t, err)
	s.region = floorOf(settings.Defaults().Replication)
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTheLocalSurfaceAnswersLikeTheWire(t *testing.T) {
	kvs := local(t).Local()
	ctx := t.Context()

	kv, err := kvs.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)

	_, err = kv.Get(ctx, "absent")
	require.ErrorIs(t, err, wasmtier.ErrNotFound, "a miss must be the tier's miss, not an outage")

	require.NoError(t, kv.Put(ctx, "session:1", []byte("alice")))
	value, err := kv.Get(ctx, "session:1")
	require.NoError(t, err)
	require.Equal(t, []byte("alice"), value)

	require.NoError(t, kv.Put(ctx, "session:2", []byte("bob")))
	keys, err := kv.Keys(ctx, "session:")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"session:1", "session:2"}, keys)

	require.NoError(t, kv.Delete(ctx, "session:1"))
	_, err = kv.Get(ctx, "session:1")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
}

func TestTheLocalSurfaceRefusesAMalformedHandle(t *testing.T) {
	kvs := local(t).Local()

	for _, handle := range []string{"", "shop", "shop/prod/id/extra"} {
		_, err := kvs.OpenKV(t.Context(), invoke.Grant{Handle: handle})
		require.ErrorIs(t, err, ErrNoID, "%q", handle)
	}
}

func TestTheLocalSurfaceSaysWhyItRefuses(t *testing.T) {
	kvs := local(t).Local()
	ctx := t.Context()

	// A sql database reached through kv: the CALLER's mistake.
	wrong, err := kvs.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/" + sqlID})
	require.NoError(t, err)
	_, err = wrong.Get(ctx, "k")
	require.ErrorIs(t, err, ErrModelUnserved)

	// A consensus this cloud does not keep: not the caller's mistake at all.
	raft, err := kvs.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/" + raftID})
	require.NoError(t, err)
	_, err = raft.Get(ctx, "k")
	require.ErrorIs(t, err, ErrConsensusUnserved)

	// An id this deployment does not name.
	missing, err := kvs.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/QmNope"})
	require.NoError(t, err)
	_, err = missing.Get(ctx, "k")
	require.ErrorIs(t, err, ErrNotDeclared)
}

func TestTheWireCodeSaysWhatToDoAboutIt(t *testing.T) {
	type testCase struct {
		err  error
		want connect.Code
	}
	for _, c := range []testCase{
		{ErrNoProject, connect.CodeInvalidArgument},
		{ErrNoEnvironment, connect.CodeInvalidArgument},
		{ErrNoID, connect.CodeInvalidArgument},
		{ErrNoKey, connect.CodeInvalidArgument},
		{ErrNotADatabase, connect.CodeFailedPrecondition},
		{ErrWrongModel, connect.CodeFailedPrecondition},

		// Nothing the caller can change makes these succeed.
		{ErrModelUnserved, connect.CodeUnimplemented},
		{ErrConsensusUnserved, connect.CodeUnimplemented},

		{ErrNotDeclared, connect.CodeNotFound},
		{ErrNotSet, connect.CodeNotFound},
	} {
		var wired *connect.Error
		require.True(t, errors.As(wire(c.err), &wired), "%v", c.err)
		require.Equal(t, c.want, wired.Code(), "%v", c.err)
	}

	// An unnamed error is Unavailable, a retry.
	var wired *connect.Error
	require.True(t, errors.As(wire(errors.New("the disk is on fire")), &wired))
	require.Equal(t, connect.CodeUnavailable, wired.Code())
}

func TestTheServiceRefusesOptionsItCannotHonour(t *testing.T) {
	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })
	host, err := mn.GenPeer()
	require.NoError(t, err)

	registry := database.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))
	good := []option{withEngines(registry), withRegister(&published{revision: 1, object: compiled()})}

	for _, bad := range []option{
		withIdle(0),
		withIdle(-time.Second),
		withClock(nil),
	} {
		_, err := build(host, append(append([]option{}, good...), bad)...)
		require.Error(t, err)
	}

	// A service with no engines can answer nothing, and says so here rather
	// than answering every call with the same refusal.
	_, err = build(host, withRegister(&published{revision: 1, object: compiled()}))
	require.ErrorIs(t, err, ErrNoEngines)

	// And one that cannot read declarations would be a service any caller
	// could point somewhere else.
	_, err = build(host, withEngines(registry))
	require.ErrorIs(t, err, ErrNoManifests)
}

func TestTheServiceTakesWhatItIsGiven(t *testing.T) {
	s := local(t,
		withSweep(17*time.Second),
		withMaxResident(3),
		withClock(func() time.Time { return time.Unix(0, 0) }),
	)

	require.Equal(t, 17*time.Second, s.sweep)
	require.Zero(t, s.Held(), "nothing is open until something is asked for")
}
