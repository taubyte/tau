package primitives

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	primitivesclient "github.com/taubyte/tau/services/primitives/client"
)

// holds reports whether h's node holds the cache called id.
func holds(h *harness, id string) bool {
	at := Spec{Project: projectID, Environment: "prod", Type: cacheKind, Name: id}
	h.caches.mu.Lock()
	defer h.caches.mu.Unlock()
	_, ok := h.caches.held[at.Prefix()]
	return ok
}

// redeployed publishes compiled as revision.
func redeployed(t *testing.T, n *network, revision uint64, compiled []byte) {
	t.Helper()
	n.reg.Publish(t, manifests.Publication{Project: projectID, Environment: "prod", Revision: revision, Compiled: compiled})
}

// getter is either arm a cache is read through.
type getter interface {
	CacheGet(ctx context.Context, grant invoke.Grant, key string) ([]byte, error)
}

// value is what g answers for key, which it must hold.
func value(t *testing.T, g getter, grant invoke.Grant, key string) string {
	t.Helper()
	got, err := g.CacheGet(t.Context(), grant, key)
	require.NoError(t, err)
	return string(got)
}

// A CRDT CACHE IS A COPY ON EVERY NODE THAT USES IT: a write is taken where it
// arrives, the node opening it later pulls what the others hold, and what either
// writes reaches the other.
func TestACrdtCacheKeepsACopyOnEveryNodeThatUsesIt(t *testing.T) {
	for _, id := range []string{pagesID, rumorsID} {
		t.Run(id, func(t *testing.T) {
			n := newNetwork(t)
			a := startingIn(t, n, newCluster())
			b := startingIn(t, n, newCluster())
			ctx := t.Context()
			pages := grantFor(id)

			require.NoError(t, a.Guest().CachePut(ctx, pages, "home", []byte("<h1>")))
			require.Equal(t, "<h1>", value(t, b.Guest(), pages, "home"), "pulled when b opened its copy")

			require.NoError(t, b.Guest().CachePut(ctx, pages, "about", []byte("<h2>")))
			require.Eventually(t, func() bool {
				got, err := a.Guest().CacheGet(ctx, pages, "about")
				return err == nil && string(got) == "<h2>"
			}, 10*time.Second, 10*time.Millisecond, "b's write never reached a")

			require.NoError(t, a.Guest().CacheDelete(ctx, pages, "home"))
			require.Eventually(t, func() bool {
				_, err := b.Guest().CacheGet(ctx, pages, "home")
				return err != nil
			}, 10*time.Second, 10*time.Millisecond, "a's delete never reached b")
			_, err := b.Guest().CacheGet(ctx, pages, "home")
			require.ErrorIs(t, err, ErrNoEntry)
			require.ErrorIs(t, err, wasmtier.ErrNotFound)

			keys, err := b.Guest().CacheList(ctx, pages, "")
			require.NoError(t, err)
			require.Equal(t, []string{"about"}, keys)
			require.True(t, holds(a, id))
			require.True(t, holds(b, id))
		})
	}
}

// A RAFT CACHE IS HELD BY THE LEADER ALONE: every call made anywhere else is made
// there, and nothing of it is held where it was asked.
func TestARaftCacheIsHeldByTheLeaderAlone(t *testing.T) {
	n := newNetwork(t)
	writer := startingIn(t, n, newCluster())
	follows := newCluster()
	follower := startingIn(t, n, follows)
	follows.follow(writer.host.ID())
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, follower.Guest().CachePut(ctx, hot, "k", []byte("v")))
	require.Equal(t, "v", value(t, writer.Guest(), hot, "k"))
	require.Equal(t, "v", value(t, follower.Guest(), hot, "k"))
	keys, err := follower.Guest().CacheList(ctx, hot, "")
	require.NoError(t, err)
	require.Equal(t, []string{"k"}, keys)
	require.NoError(t, follower.Guest().CacheDelete(ctx, hot, "k"))
	_, err = writer.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry)

	require.True(t, holds(writer, hotID))
	require.False(t, holds(follower, hotID), "a follower holds nothing of a raft cache")

	// OVER THE WIRE TOO, the follower sending each call on.
	remote, err := primitivesclient.New(writer.in).At(follower.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	client := guestOf(t, remote)
	require.NoError(t, client.CachePut(ctx, hot, "w", []byte("wire")))
	require.Equal(t, "wire", value(t, client, hot, "w"))
	keys, err = client.CacheList(ctx, hot, "w")
	require.NoError(t, err)
	require.Equal(t, []string{"w"}, keys)
	require.NoError(t, client.CacheDelete(ctx, hot, "w"))
	_, err = client.CacheGet(ctx, hot, "w")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.False(t, holds(follower, hotID))
}

// in is the grant for one instance of the cache called id, as the compute tier
// hands it on once the instance is admitted.
func in(id, instance string) invoke.Grant {
	g := grantFor(id)
	g.Handle += "/" + instance
	return g
}

// EACH INSTANCE OF A CACHE IS A STORE OF ITS OWN, held where its cache is: here the
// raft leader, a follower sending each call on with the instance it named. A cache
// of many refuses a call naming none, and a cache of one refuses an instance.
func TestEachInstanceOfACacheIsAStoreOfItsOwn(t *testing.T) {
	n := newNetwork(t)
	writer := startingIn(t, n, newCluster())
	follows := newCluster()
	follower := startingIn(t, n, follows)
	follows.follow(writer.host.ID())
	ctx := t.Context()
	general, lobby := in(roomsID, "general"), in(roomsID, "lobby")

	require.NoError(t, follower.Guest().CachePut(ctx, general, "greeting", []byte("hello")))
	require.Equal(t, "hello", value(t, writer.Guest(), general, "greeting"))
	_, err := writer.Guest().CacheGet(ctx, lobby, "greeting")
	require.ErrorIs(t, err, ErrNoEntry, "another instance is another store")
	require.NoError(t, follower.Guest().CachePut(ctx, lobby, "greeting", []byte("hi")))
	require.Equal(t, "hello", value(t, follower.Guest(), general, "greeting"))
	require.Equal(t, "hi", value(t, follower.Guest(), lobby, "greeting"))

	_, err = writer.Guest().CacheGet(ctx, grantFor(roomsID), "greeting")
	require.ErrorIs(t, err, ErrNoInstance)
	_, err = writer.Guest().CacheGet(ctx, in(roomsID, ""), "greeting")
	require.ErrorIs(t, err, ErrNoInstance)
	require.ErrorIs(t, writer.Guest().CachePut(ctx, in(pagesID, "general"), "k", nil), ErrInstanceUndeclared)

	// OVER THE WIRE, the instance travels on the Ref.
	remote, err := primitivesclient.New(writer.in).At(follower.host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { remote.Close() })
	client := guestOf(t, remote)
	require.Equal(t, "hi", value(t, client, lobby, "greeting"))
	keys, err := client.CacheList(ctx, general, "")
	require.NoError(t, err)
	require.Equal(t, []string{"greeting"}, keys)
	require.NoError(t, client.CacheDelete(ctx, general, "greeting"))
	_, err = client.CacheGet(ctx, general, "greeting")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.Equal(t, "hi", value(t, client, lobby, "greeting"))
	_, err = client.CacheGet(ctx, grantFor(roomsID), "greeting")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

// A REPLICATED RAFT CACHE IS WRITTEN AT THE LEADER AND READ WHERE IT IS ASKED: the
// follower keeps a copy, answers reads from it, and sends every write on.
func TestAReplicatedRaftCacheIsReadWhereItIsAsked(t *testing.T) {
	n := newNetwork(t)
	writer := startingIn(t, n, newCluster())
	follows := newCluster()
	follower := startingIn(t, n, follows)
	follows.follow(writer.host.ID())
	ctx := t.Context()
	mirror := grantFor(mirrorID)

	require.NoError(t, follower.Guest().CachePut(ctx, mirror, "k", []byte("one")))
	require.Equal(t, "one", value(t, writer.Guest(), mirror, "k"))
	require.Equal(t, "one", value(t, follower.Guest(), mirror, "k"), "pulled when the follower opened its copy")
	require.True(t, holds(follower, mirrorID), "the follower reads from a copy of its own")

	require.NoError(t, writer.Guest().CachePut(ctx, mirror, "k", []byte("two")))
	require.Eventually(t, func() bool {
		got, err := follower.Guest().CacheGet(ctx, mirror, "k")
		return err == nil && string(got) == "two"
	}, 10*time.Second, 10*time.Millisecond, "the leader's write never reached the follower's copy")

	// A follower losing a lead it never had keeps its copy: only the holder of a
	// cache the leader alone answers lets it go.
	follower.cycle(ctx)
	require.True(t, holds(follower, mirrorID))
}

// A NODE THAT NO LONGER LEADS LETS GO OF WHAT IT HELD AS LEADER, at the next pass
// or the next call, whichever comes first; what every node keeps a copy of stays.
func TestANodeThatNoLongerLeadsLetsGoOfWhatItHeld(t *testing.T) {
	ctx := t.Context()

	h := starting(t)
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(hotID), "k", []byte("v")))
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(pagesID), "k", []byte("v")))
	h.cycle(ctx)
	require.True(t, holds(h, hotID), "a leader keeps what it holds")
	h.cluster.stepDown()
	h.cycle(ctx)
	require.False(t, holds(h, hotID))
	require.True(t, holds(h, pagesID), "a copy is no leader's to let go")

	err := h.Answers().CachePut(ctx, grantFor(hotID), "k", []byte("v"))
	require.ErrorIs(t, err, wasmtier.ErrNotWritable, "the leader it names is on no swarm")
	var named NotLeading
	require.ErrorAs(t, err, &named)
	require.Equal(t, elsewhere.String(), named.Leader)

	// Asked before the pass comes round.
	h = starting(t)
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(hotID), "k", []byte("v")))
	h.cluster.stepDown()
	_, err = h.Answers().CacheGet(ctx, grantFor(hotID), "k")
	require.ErrorIs(t, err, wasmtier.ErrNotWritable)
	require.False(t, holds(h, hotID))
}

// A CACHE NOTHING IN IS LIVE IS LET GO, and the next call brings it up empty.
func TestACacheWithNothingLiveIsLetGo(t *testing.T) {
	h := starting(t)
	ctx := t.Context()
	pages := grantFor(pagesID)

	require.NoError(t, h.Guest().CachePut(ctx, pages, "k", []byte("v")))
	h.cycle(ctx)
	require.True(t, holds(h, pagesID))

	h.clock.advance(2 * time.Minute)
	h.cycle(ctx)
	require.False(t, holds(h, pagesID), "every entry expired")

	_, err := h.Guest().CacheGet(ctx, pages, "k")
	require.ErrorIs(t, err, ErrNoEntry)
	require.True(t, holds(h, pagesID), "brought up again by the call")
}

// A REDEPLOY THAT CHANGES A CACHE'S CEILING counts the same entries under the new
// one.
func TestARedeployCountsTheSameEntriesUnderTheNewCeiling(t *testing.T) {
	n := newNetwork(t)
	h := startingIn(t, n, newCluster())
	ctx := t.Context()
	hot := grantFor(hotID)
	big := []byte(strings.Repeat("x", 100))

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v")))
	err := h.Guest().CachePut(ctx, hot, "big", big)
	require.ErrorIs(t, err, ErrTooLarge)
	require.ErrorIs(t, err, wasmtier.ErrTooLarge, "a cache's own arm for a value larger than it")

	redeployed(t, n, 2, compiledWith(t, "256B"))
	require.Eventually(t, func() bool { return h.Guest().CachePut(ctx, hot, "big", big) == nil },
		10*time.Second, 10*time.Millisecond, "the new ceiling was never read")
	require.Equal(t, "v", value(t, h.Guest(), hot, "k"), "the entries outlived the redeploy")
}

// EVERY REFUSAL A CACHE CALL CAN MEET, as the tier and the wire each name it.
func TestACacheCallIsRefusedByName(t *testing.T) {
	h := starting(t)
	ctx := t.Context()
	pages := grantFor(pagesID)

	_, err := h.Guest().CacheGet(ctx, pages, "missing")
	require.ErrorIs(t, err, ErrNoEntry)
	require.ErrorIs(t, err, wasmtier.ErrNotFound)

	require.ErrorIs(t, h.Guest().CachePut(ctx, pages, "", []byte("v")), ErrNoKey)
	_, err = h.Guest().CacheGet(ctx, pages, "")
	require.ErrorIs(t, err, ErrNoKey)
	require.ErrorIs(t, h.Guest().CacheDelete(ctx, pages, ""), ErrNoKey)

	_, err = h.Guest().CacheGet(ctx, grantFor(jobsID), "k")
	require.ErrorIs(t, err, ErrNotACache)
	_, err = h.Guest().CacheList(ctx, grantFor("0e5b5d0c-58a6-4b06-a4a8-6a4b3a1a0f53"), "")
	require.ErrorIs(t, err, ErrNotDeclared)
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	require.ErrorIs(t, keepsConsensus("paxos"), ErrConsensusUnserved)
	for _, c := range []string{cacheRaft, specs.CacheConsensusCrdt, specs.CacheConsensusGossip} {
		require.NoError(t, keepsConsensus(c))
	}

	bad := pages
	bad.Handle = "no-handle"
	_, err = h.Guest().CacheGet(ctx, bad, "k")
	require.Error(t, err)
	require.Error(t, h.Guest().CachePut(ctx, bad, "k", nil))
	require.Error(t, h.Guest().CacheDelete(ctx, bad, "k"))
	_, err = h.Guest().CacheList(ctx, bad, "")
	require.Error(t, err)

	// OVER THE WIRE, by status.
	client, _ := wired(t)
	_, err = client.CacheGet(ctx, pages, "missing")
	require.ErrorIs(t, err, wasmtier.ErrNotFound)
	err = client.CachePut(ctx, grantFor(hotID), "big", []byte(strings.Repeat("x", 100)))
	require.ErrorIs(t, err, wasmtier.ErrTooLarge)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(client.CachePut(ctx, pages, "", nil)))
	_, err = client.CacheList(ctx, grantFor(jobsID), "")
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a status four rows share names none")
	_, err = client.CacheGet(ctx, bad, "k")
	require.Error(t, err)
	require.Error(t, client.CachePut(ctx, bad, "k", nil))
	require.Error(t, client.CacheDelete(ctx, bad, "k"))
	_, err = client.CacheList(ctx, bad, "")
	require.Error(t, err)
}

// A NODE WITH NO PUBSUB CANNOT KEEP A COPY, and says so; the leader's own memory
// needs none.
func TestACopyNeedsLinks(t *testing.T) {
	h := starting(t)
	ctx := t.Context()
	h.caches.link(nil)

	_, err := h.Answers().CacheGet(ctx, grantFor(pagesID), "k")
	require.ErrorIs(t, err, ErrNoLinks)
	require.False(t, holds(h, pagesID))
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(hotID), "k", []byte("v")))
}

// A CLOSED SERVICE answers no cache call and holds none.
func TestAClosedServiceHoldsNoCache(t *testing.T) {
	h := starting(t)
	ctx := t.Context()
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(pagesID), "k", []byte("v")))
	require.NoError(t, h.Guest().CachePut(ctx, grantFor(hotID), "k", []byte("v")))

	require.NoError(t, h.Close())
	require.False(t, holds(h, pagesID))
	require.False(t, holds(h, hotID))
	_, err := h.Answers().CacheGet(ctx, grantFor(pagesID), "k")
	require.ErrorIs(t, err, ErrClosed)
}
