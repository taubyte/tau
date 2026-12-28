package database

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	cm "github.com/taubyte/tau/services/cm/client"
	dbclient "github.com/taubyte/tau/services/database/client"
	"github.com/taubyte/tau/services/database/model"
)

// reachedBy is the client a worker reaches a database service with, beside the remote
// another database node asks it through, each call sent again while it answers
// Unavailable or never reached the service.
type reachedBy struct {
	wasmtier.KVs
	t      testing.TB
	remote *remote
}

func (r reachedBy) hold(ctx context.Context, at address) (keeper, error) {
	return again(r.t, wired{}, func() (keeper, error) { return r.remote.Hold(ctx, at) })
}

func (r reachedBy) digest(ctx context.Context, at address) (keeper, error) {
	return again(r.t, wired{}, func() (keeper, error) { return r.remote.Digest(ctx, at) })
}

// reaching is a real service on one host and the client and a remote on another.
func reaching(t *testing.T, holds *says) reachedBy {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)

	registry := model.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	s := serveOn(t, mn, reg, cm.Defaults().Replication,
		withEngines(registry),
		withHoldings(holds),
		withIdle(time.Hour))

	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	reached := dbclient.New(caller)
	t.Cleanup(func() { reached.Close() })
	client, err := reached.At(s.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	other, err := dialRemote(caller.Host(), s.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { other.Close() })
	return reachedBy{KVs: resent(t, wired{}, client), t: t, remote: other}
}

func sessionsGrant() invoke.Grant {
	return invoke.Grant{Kind: "database", Label: "sessions", Handle: projectID + "/prod/" + kvID}
}

func TestAClientReadsAndWritesThroughTheService(t *testing.T) {
	client := reaching(t, &says{held: true})
	ctx := t.Context()

	kv, err := client.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)

	// A miss is the tier's miss and never an outage.
	_, err = kv.Get(ctx, "absent")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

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

	// DELETING WHAT IS NOT THERE SUCCEEDS: the caller wanted it gone.
	require.NoError(t, kv.Delete(ctx, "absent"))
}

func TestAMalformedHandleOpensNothing(t *testing.T) {
	client := reaching(t, &says{held: true})

	for _, handle := range []string{"", "shop", "shop/prod", "shop/prod/id/inst/extra", "shop/prod//inst"} {
		_, err := client.OpenKV(t.Context(), invoke.Grant{Handle: handle})
		require.ErrorIs(t, err, dbclient.ErrNoID, "%q", handle)
	}
}

func TestAClientAsksForADigestAndAHold(t *testing.T) {
	client := reaching(t, &says{held: true})
	ctx := t.Context()

	at := address{project: projectID, environment: "prod", id: kvID}

	held, err := client.hold(ctx, at)
	require.NoError(t, err)
	require.True(t, held.held)

	first, err := client.digest(ctx, at)
	require.NoError(t, err)
	require.True(t, first.held)

	// The digest follows the data, since equal digests are the release gate.
	kv, err := client.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)
	require.NoError(t, kv.Put(ctx, "session:1", []byte("alice")))

	second, err := client.digest(ctx, at)
	require.NoError(t, err)
	require.NotEqual(t, first.sum, second.sum, "a write did not move the digest")
	require.Equal(t, first.keys+1, second.keys)
}

func TestAClientHearsHeldFalse(t *testing.T) {
	client := reaching(t, &says{held: false})

	answer, err := client.digest(t.Context(), address{project: projectID, environment: "prod", id: kvID})
	require.NoError(t, err)
	require.False(t, answer.held)
	require.Empty(t, answer.sum)
}

func TestAClientSeesWhyItWasRefused(t *testing.T) {
	client := reaching(t, &says{held: true})
	ctx := t.Context()

	_, err := client.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/QmNotDeclared"})
	require.NoError(t, err, "opening carries no call")

	kv, err := client.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/QmNotDeclared"})
	require.NoError(t, err)
	_, err = kv.Get(ctx, "k")
	require.Error(t, err)

	// A sql database reached through kv is the caller's mistake and says so.
	wrong, err := client.OpenKV(ctx, invoke.Grant{Handle: projectID + "/prod/" + sqlID})
	require.NoError(t, err)
	_, err = wrong.Get(ctx, "k")
	require.Error(t, err)
}

// The database service as a worker reaches it: whichever node discovery finds serving
// it, each kv call through that node.
func TestAKvIsReachedOnTheNodeDiscoveryFinds(t *testing.T) {
	ctx := t.Context()
	mn := peertest.Net(t)
	reg := registered(t, mn)
	registry := model.NewRegistry()
	require.NoError(t, registry.Register(ctx, &accounting{}))
	s := serveOn(t, mn, reg, cm.Defaults().Replication,
		withEngines(registry),
		withHoldings(&says{held: true}),
		withIdle(time.Hour))

	p := mn.Mock(ctx)
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	kvs := dbclient.New(p)
	t.Cleanup(func() { kvs.Close() })

	_, err := kvs.OpenKV(ctx, invoke.Grant{Handle: "shop/prod"})
	require.ErrorIs(t, err, dbclient.ErrNoID)
	kv, err := kvs.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)

	// NOBODY SERVES IT YET: a call says so once the retry runs out.
	_, err = kv.Get(ctx, "session:1")
	require.Error(t, err)
	require.NotErrorIs(t, err, wasmtier.ErrNotFound)

	servicetest.Meet(t, mn, p, s.node, dbclient.Protocol)

	// FROM HERE THE CALLER WAITS AS A NODE DOES: a dropped connection makes its
	// discovery doubt the node for as long as it takes to connect again, which is
	// longer than the moment a call that should find nobody is given.
	rpc.SetRetry(p, rpc.Retry{})
	found := dbclient.New(p)
	t.Cleanup(func() { found.Close() })
	kv, err = resent(t, wired{}, found).OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)
	_, err = kv.Get(ctx, "session:1")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.NoError(t, kv.Put(ctx, "session:1", []byte("alice")))
	value, err := kv.Get(ctx, "session:1")
	require.NoError(t, err)
	require.Equal(t, []byte("alice"), value)
	keys, err := kv.Keys(ctx, "session:")
	require.NoError(t, err)
	require.Equal(t, []string{"session:1"}, keys)
	require.NoError(t, kv.Delete(ctx, "session:1"))
	keys, err = kv.Keys(ctx, "session:")
	require.NoError(t, err)
	require.Empty(t, keys)
}
