package database

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/database"
	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	cm "github.com/taubyte/tau/services/cm/client"
	dbclient "github.com/taubyte/tau/services/database/client"
)

// reachedBy is the client a worker reaches a database service with, beside the remote
// another database node asks it through.
type reachedBy struct {
	*dbclient.Client
	remote *remote
}

// reaching is a real service on one host and the client and a remote on another.
func reaching(t *testing.T, holds *says) reachedBy {
	t.Helper()

	mn := peertest.Net(t)
	reg := registered(t, mn)

	registry := database.NewRegistry()
	require.NoError(t, registry.Register(t.Context(), &accounting{}))

	s, _ := serveOn(t, mn, reg, cm.Defaults().Replication,
		withEngines(registry),
		withHoldings(holds),
		withIdle(time.Hour))

	caller := mn.Mock(t.Context())
	t.Cleanup(caller.Close)
	require.NoError(t, mn.LinkAll())
	client, err := dbclient.NewClient(caller.Host(), s.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { client.Close() })
	other, err := dialRemote(caller.Host(), s.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { other.Close() })
	return reachedBy{Client: client, remote: other}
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

	held, err := client.remote.Hold(ctx, at)
	require.NoError(t, err)
	require.True(t, held.held)

	first, err := client.remote.Digest(ctx, at)
	require.NoError(t, err)
	require.True(t, first.held)

	// The digest follows the data, since equal digests are the release gate.
	kv, err := client.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)
	require.NoError(t, kv.Put(ctx, "session:1", []byte("alice")))

	second, err := client.remote.Digest(ctx, at)
	require.NoError(t, err)
	require.NotEqual(t, first.sum, second.sum, "a write did not move the digest")
	require.Equal(t, first.keys+1, second.keys)
}

func TestAClientHearsHeldFalse(t *testing.T) {
	client := reaching(t, &says{held: false})

	answer, err := client.remote.Digest(t.Context(), address{project: projectID, environment: "prod", id: kvID})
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
	registry := database.NewRegistry()
	require.NoError(t, registry.Register(ctx, &accounting{}))
	s, _ := serveOn(t, mn, reg, cm.Defaults().Replication,
		withEngines(registry),
		withHoldings(&says{held: true}),
		withIdle(time.Hour))

	found := &network{}
	p := mn.Mock(ctx)
	t.Cleanup(p.Close)
	require.NoError(t, mn.LinkAll())
	caller := &machine{Node: p, Served: service.NewServed(p.Host(), found), root: t.TempDir(), sections: map[string]func(any) error{}}
	rpc.SetRetry(p, rpc.Retry{For: 50 * time.Millisecond})
	kvs := dbclient.KVsOn(as{machine: caller, name: "worker"})
	t.Cleanup(func() { kvs.Close() })

	_, err := kvs.OpenKV(ctx, invoke.Grant{Handle: "shop/prod"})
	require.ErrorIs(t, err, dbclient.ErrNoID)
	kv, err := kvs.OpenKV(ctx, sessionsGrant())
	require.NoError(t, err)

	// NOBODY SERVES IT YET: a call says so once the retry runs out.
	_, err = kv.Get(ctx, "session:1")
	require.Error(t, err)
	require.NotErrorIs(t, err, wasmtier.ErrNotFound)

	found.set(dbclient.Protocol, s.host.ID())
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
