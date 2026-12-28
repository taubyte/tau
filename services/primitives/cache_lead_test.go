package primitives

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	wasmtier "github.com/taubyte/tau/pkg/invoke/wasm"
)

// heldOf is what h's node holds of the cache called id.
func heldOf(h *harness, id string) (*holding, bool) {
	at := Spec{Project: projectID, Environment: "prod", Type: cacheKind, Name: id}
	h.caches.mu.Lock()
	defer h.caches.mu.Unlock()
	held, ok := h.caches.held[at.Prefix()]
	return held, ok
}

// readsHot waits until h reads hot at size, held as m: a redeploy reaches a node in
// its own time.
func readsHot(t *testing.T, h *harness, size int64, m mode) {
	t.Helper()
	at, err := addressFrom(grantFor(hotID).Handle)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		d, err := h.declare.cache(t.Context(), at)
		return err == nil && d.config.Size == size && d.mode() == m
	}, 10*time.Second, 10*time.Millisecond, "the redeploy was never read")
}

var (
	inMemory = mode{leaderOnly: true}
	asACopy  = mode{copied: true}
)

// A NODE THAT WINS THE LEAD BACK STARTS EMPTY, with no pass between: what it held
// before is not the cache any more, since another leader took writes it never saw.
func TestANodeThatWinsTheLeadBackStartsEmpty(t *testing.T) {
	n := newNetwork(t)
	first, second := newCluster(), newCluster()
	a := startingIn(t, n, first)
	b := startingIn(t, n, second)
	second.follow(a.host.ID())
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, a.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	first.follow(b.host.ID())
	second.lead()
	require.NoError(t, b.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	second.follow(a.host.ID())
	first.lead()

	_, err := a.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry, "a answered from what it held before b led")
}

// A LEADER THAT STEPS DOWN IN ITS TERM ANSWERS NOTHING MORE: not a call that read it
// led and was still being made, nor one made since; the lead it wins next is in a
// later term, and starts empty.
func TestALeaderThatStepsDownInItsTermAnswersNothingMore(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))

	waiting := fc.pause()
	var found []byte
	got := make(chan error, 1)
	go func() {
		v, err := h.Answers().CacheGet(ctx, hot, "k")
		found = v
		got <- err
	}()
	<-waiting.read
	fc.stepDown()
	close(waiting.resume)
	err := <-got
	require.ErrorIs(t, err, ErrLeadMoved, "what a Get found once this node stopped leading was given")
	require.NotErrorIs(t, err, ErrUncertain, "a read is no write")
	require.Nil(t, found)

	fc.lead()
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	waiting = fc.pause()
	go func() { got <- h.Answers().CachePut(ctx, hot, "k", []byte("v3")) }()
	<-waiting.read
	fc.stepDown()
	close(waiting.resume)
	err = <-got
	require.ErrorIs(t, err, ErrLeadMoved)
	require.ErrorIs(t, err, ErrUncertain, "a write refused once it ran may have landed")

	_, err = h.Answers().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, wasmtier.ErrNotWritable)
	require.False(t, holds(h, hotID), "a node that leads in no term holds nothing as leader")

	fc.lead()
	_, err = h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry)
}

// A LEADER IN A NEW TERM STARTS EMPTY, whether or not this node saw itself lose the
// lead in between, and the pass lets go of what an earlier term kept.
func TestALeaderInANewTermStartsEmpty(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	fc.stepDown()
	fc.lead()
	_, err := h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry, "lost and won back between two passes")

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	fc.MockCluster.NextTerm()
	_, err = h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry, "a term this node never saw end")

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v3")))
	h.cycle(ctx)
	require.Equal(t, "v3", value(t, h.Guest(), hot, "k"), "the pass keeps what this leadership holds")
	fc.MockCluster.NextTerm()
	h.cycle(ctx)
	require.False(t, holds(h, hotID), "the pass lets go of what an earlier term held")
}

// A MEMBER BUILT AGAIN STARTS EMPTY, in the same term: it is another member, whose
// lead is not the one the entries were written under.
func TestAMemberBuiltAgainStartsEmpty(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	fc.MockCluster.Replace()
	_, err := h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry)
}

// A LATE CALL LEAVES A LATER LEADERSHIP'S CACHE ALONE: a call that read the lead
// before it moved is refused, before it writes, rather than letting go of what a
// call made since brought up.
func TestALateCallLeavesALaterLeadershipsCacheAlone(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))

	waiting := fc.pause()
	late := make(chan error, 1)
	go func() { late <- h.Answers().CachePut(ctx, hot, "k", []byte("late")) }()
	<-waiting.read
	fc.MockCluster.NextTerm()
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	close(waiting.resume)

	err := <-late
	require.ErrorIs(t, err, ErrLeadMoved)
	require.NotErrorIs(t, err, ErrUncertain, "refused before it wrote anything")
	require.Equal(t, "v2", value(t, h.Guest(), hot, "k"))
}

// A LATE REFUSAL LEAVES A LATER LEADERSHIP'S CACHE ALONE: a call that read this node
// was not leading lets go of nothing the node brought up once it led again.
func TestALateRefusalLeavesALaterLeadershipsCacheAlone(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	fc.stepDown()

	waiting := fc.pause()
	late := make(chan error, 1)
	go func() {
		_, err := h.Answers().CacheGet(ctx, hot, "k")
		late <- err
	}()
	<-waiting.read
	fc.lead()
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	close(waiting.resume)

	require.ErrorIs(t, <-late, wasmtier.ErrNotWritable)
	require.Equal(t, "v2", value(t, h.Guest(), hot, "k"))
}

// A PASS KEEPS WHAT THE LEADERSHIP IT READ BROUGHT UP: it reads the lead as it
// decides, so a call made once this node led again is answered from a cache the pass
// does not let go of.
func TestAPassKeepsWhatTheLeadershipItReadBroughtUp(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	hot := grantFor(hotID)
	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	fc.stepDown()

	waiting := fc.pause()
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		h.cycle(ctx)
	}()
	<-waiting.read
	// The pass reads the lead while it holds the caches, so no call can bring a cache
	// up between what it read and what it lets go of.
	if h.caches.mu.TryLock() {
		h.caches.mu.Unlock()
		close(waiting.resume)
		<-swept
		t.Fatal("the pass read the lead without holding the caches")
	}
	fc.lead()
	put := make(chan error, 1)
	go func() { put <- h.Guest().CachePut(ctx, hot, "k", []byte("v2")) }()
	close(waiting.resume)
	<-swept

	require.NoError(t, <-put)
	require.Equal(t, "v2", value(t, h.Guest(), hot, "k"))
}

// A REDEPLOY READ ON A NEW LEADERSHIP STARTS EMPTY: entries an earlier one kept are
// not counted again under the new ceiling.
func TestARedeployReadOnANewLeadershipStartsEmpty(t *testing.T) {
	n := newNetwork(t)
	fc := newCluster()
	h := startingIn(t, n, fc)
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	fc.MockCluster.NextTerm()
	redeployed(t, n, 2, compiledWith(t, "256B"))
	readsHot(t, h, 256, inMemory)

	_, err := h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry)
	held, ok := heldOf(h, hotID)
	require.True(t, ok)
	require.Equal(t, int64(256), held.config.Size)
}

// A REDEPLOY THAT CHANGES HOW A CACHE IS HELD BRINGS IT UP ANEW: memory of the
// leader's own becomes a copy linked to the others', and back, rather than the same
// entries under the new declaration.
func TestARedeployThatChangesHowACacheIsHeldBringsItUpAnew(t *testing.T) {
	n := newNetwork(t)
	h := startingIn(t, n, newCluster())
	ctx := t.Context()
	hot := grantFor(hotID)

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v1")))
	redeployed(t, n, 2, compiledHot(t, "consensus: raft\nsize: 64B\nreplicated: true\n"))
	readsHot(t, h, 64, asACopy)
	_, err := h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry, "the leader's memory was read as a copy")
	held, ok := heldOf(h, hotID)
	require.True(t, ok)
	require.Equal(t, asACopy, held.mode)
	require.NotNil(t, held.copy)

	require.NoError(t, h.Guest().CachePut(ctx, hot, "k", []byte("v2")))
	redeployed(t, n, 3, compiled(t))
	readsHot(t, h, 64, inMemory)
	_, err = h.Guest().CacheGet(ctx, hot, "k")
	require.ErrorIs(t, err, ErrNoEntry, "a copy was read as the leader's memory")
	held, ok = heldOf(h, hotID)
	require.True(t, ok)
	require.Equal(t, inMemory, held.mode)
	require.Nil(t, held.copy)
}

// A COPY OUTLIVES EVERY LEADERSHIP: crdt, gossip and a replicated raft cache keep
// what they hold however the lead moves, a write refused on a follower included.
func TestACopyOutlivesEveryLeadership(t *testing.T) {
	fc := newCluster()
	h := startingOn(t, fc)
	ctx := t.Context()
	copies := []string{pagesID, rumorsID, mirrorID}
	for _, id := range copies {
		require.NoError(t, h.Guest().CachePut(ctx, grantFor(id), "k", []byte("v")))
	}

	fc.stepDown()
	require.ErrorIs(t, h.Answers().CachePut(ctx, grantFor(mirrorID), "k", []byte("w")), wasmtier.ErrNotWritable)
	for _, id := range copies {
		require.Equal(t, "v", value(t, h.Guest(), grantFor(id), "k"), id)
	}
	fc.lead()
	fc.MockCluster.Replace()
	h.cycle(ctx)
	for _, id := range copies {
		require.True(t, holds(h, id), id)
		require.Equal(t, "v", value(t, h.Guest(), grantFor(id), "k"), id)
	}
}
