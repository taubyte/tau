package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	blockformat "github.com/ipfs/go-block-format"
	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/crypto"
	libp2ppeer "github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multihash"
	"github.com/samyfodil/musql/replication"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/proto/codec"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1/registryv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/registry/client"
)

// unkept is a cid nothing kept.
func unkept(t *testing.T) cid.Cid {
	t.Helper()
	sum, err := multihash.Sum([]byte("never kept"), multihash.SHA2_256, -1)
	require.NoError(t, err)
	return cid.NewCidV1(cid.Raw, sum)
}

func TestAnArtifactKeptIsResolvedAndRead(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(3, 2), quick)
	b := content(1, 3<<20)
	k := c.keepOn(0, shop("c1"), b)
	require.Equal(t, uint64(len(b)), k.Size)
	require.Equal(t, shop("c1"), k.Identity)
	require.Equal(t, 1, k.Holders, "one registry node is all the region has")

	a, err := c.resolved(0, shop("c1"))
	require.NoError(t, err)
	require.Equal(t, k.Artifact, a)
	require.Equal(t, b, c.bytesOf(c.at(0), k.CID))
	require.Equal(t, b, c.here(0, k.CID))

	// FROM A NODE RUNNING NO REGISTRY, through the one its discovery finds.
	cl := c.discovered()
	a, err = rpctest.Again(t, func() (client.Artifact, error) { return cl.Resolve(ctx, shop("c1")) })
	require.NoError(t, err)
	require.Equal(t, k.Artifact, a)
	require.Equal(t, b, c.bytesOf(cl, k.CID))

	same, err := rpctest.Again(t, func() (client.Kept, error) {
		return cl.Keep(ctx, shop("c2"), client.Limits{}, c.built(b))
	})
	require.NoError(t, err)
	require.Equal(t, k.CID, same.CID, "bytes are kept once, whatever names them")

	empty, err := rpctest.Again(t, func() (client.Kept, error) {
		return cl.Keep(ctx, shop("c3"), client.Limits{}, c.built(nil))
	})
	require.NoError(t, err)
	require.Zero(t, empty.Size)
	require.Empty(t, c.bytesOf(cl, empty.CID), "an empty artifact reads as nothing")
}

// EACH ENVIRONMENT BUILDS A COMMIT FOR ITSELF: two builds of one commit are two
// artifacts, each resolved as its own environment kept it, from every node and from a
// reader caching the index, and keeping one again re-points only that one.
func TestEachEnvironmentResolvesWhatItBuilt(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, holding(2, 2), quick)
	prodBytes, stagingBytes := content(30, 300<<10), content(31, 300<<10)
	prod := c.keepOn(0, shopIn("prod", "c1"), prodBytes)
	staging := c.keepOn(1, shopIn("staging", "c1"), stagingBytes)
	require.NotEqual(t, prod.CID, staging.CID)
	require.Equal(t, shopIn("staging", "c1"), staging.Identity)

	x := c.discovered().Index()
	t.Cleanup(func() { x.Close() })
	resolves := func(id client.Identity, want client.Artifact) {
		t.Helper()
		for i := range c.nodes {
			waitFor(t, func() bool {
				a, err := c.at(i).Resolve(ctx, id)
				return err == nil && assert.ObjectsAreEqual(want, a)
			}, fmt.Sprintf("node %d never resolved %s's build as its own", i, id.Environment))
		}
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			a, err := x.Resolve(ctx, id)
			assert.NoError(ct, err)
			assert.Equal(ct, want, a)
		}, 10*time.Second, 20*time.Millisecond)
	}
	resolves(prod.Identity, prod.Artifact)
	resolves(staging.Identity, staging.Artifact)
	require.Equal(t, prodBytes, c.bytesOf(c.at(1), prod.CID))
	require.Equal(t, stagingBytes, c.bytesOf(c.at(0), staging.CID))
	_, err := c.resolved(0, shopIn("preview", "c1"))
	require.ErrorIs(t, err, client.ErrNotFound, "an environment that built nothing has nothing, whatever another built of the commit")

	rebuilt := c.keepOn(0, shopIn("staging", "c1"), content(32, 300<<10))
	resolves(staging.Identity, rebuilt.Artifact)
	a, err := rpctest.Again(t, func() (client.Artifact, error) { return x.Resolve(ctx, prod.Identity) })
	require.NoError(t, err)
	require.Equal(t, prod.Artifact, a, "a keep for one environment re-points nothing of another's")
	waitFor(t, func() bool { return len(c.holders(staging.CID)) == 0 }, "staging's first build was kept once nothing named it")
	require.Equal(t, prodBytes, c.here(0, prod.CID))
}

// THE SAME BYTES TWO ENVIRONMENTS BUILT ARE ONE DAG: one root, its blocks stored once
// on each node holding it and the index naming each holder once. The root is kept
// while either artifact names it, and let go once neither does.
func TestTheSameBytesTwoEnvironmentsBuiltAreKeptOnce(t *testing.T) {
	c := newCloud(t, 2, holding(2, 2), quick)
	b := content(33, 600<<10)
	prod := c.keepOn(0, shopIn("prod", "c1"), b)
	both := c.desired(prod.CID, 2)
	waitFor(t, func() bool {
		return slices.Equal(c.holders(prod.CID), both) && c.indexedEverywhere(prod.CID, both)
	}, "both nodes never held prod's build")
	blocks := make([]int, len(c.regs))
	for i, s := range c.regs {
		blocks[i] = blocksHere(t, s)
		require.Greater(t, blocks[i], 1, "the bytes are more than one block")
	}

	staging := c.keepOn(1, shopIn("staging", "c1"), b)
	require.Equal(t, prod.CID, staging.CID, "one root")
	require.NotEqual(t, prod.Identity, staging.Identity, "two artifacts")
	for i, s := range c.regs {
		require.Equal(t, blocks[i], blocksHere(t, s), "node %d stored the bytes again", i)
	}
	// The node writing the index applied staging's keep before the keep returned, and
	// every node comes to hold what it wrote.
	waitFor(t, func() bool { return c.indexedEverywhere(prod.CID, both) }, "each holder is not named once")
	for _, id := range []client.Identity{prod.Identity, staging.Identity} {
		a, err := c.resolved(0, id)
		require.NoError(t, err)
		require.Equal(t, prod.CID, a.CID)
	}

	// ONE ARTIFACT RE-POINTED, the other still names the root: it stays held, its
	// blocks unswept, once both nodes hold what prod builds now.
	other := content(34, 600<<10)
	moved := c.keepOn(0, shopIn("prod", "c1"), other)
	waitFor(t, func() bool { return len(c.holders(moved.CID)) == 2 }, "both nodes never held prod's new build")
	for i, s := range c.regs {
		collected(t, s)
		require.Equal(t, b, c.here(i, staging.CID), "node %d let go of what staging still names", i)
	}
	waitFor(t, func() bool { return c.indexedEverywhere(staging.CID, both) }, "the index let go of a root staging still names")

	// NEITHER NAMING IT, it is let go everywhere, and the artifacts share the new root.
	again := c.keepOn(1, shopIn("staging", "c1"), other)
	require.Equal(t, moved.CID, again.CID)
	waitFor(t, func() bool { return len(c.holders(staging.CID)) == 0 && c.indexedEverywhere(staging.CID, nil) },
		"the root nothing names was kept")
	root, err := cid.Decode(staging.CID)
	require.NoError(t, err)
	for i, s := range c.regs {
		waitFor(t, func() bool { return collectedAway(t, s, root) }, "the root nothing names was never collected")
		require.Equal(t, other, c.here(i, again.CID))
	}
}

// A READER CACHES WHAT THE INDEX ANSWERED, bound to the artifact it names: a keep
// naming that artifact again is what it reads once the registry says so, another
// artifact's keep changes nothing it holds, and what nothing kept is asked each time.
func TestAReaderCachesTheIndexUntilItsArtifactChanges(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 3, holding(3, 2), quick)
	x := c.discovered().Index()
	t.Cleanup(func() { x.Close() })

	var err error
	waitFor(t, func() bool {
		_, err = x.Resolve(ctx, shop("c1"))
		return !rpc.Reads{}.Again(err)
	}, "every resolve was Unavailable")
	require.ErrorIs(t, err, client.ErrNotFound)
	require.Zero(t, x.Held(), "an absence is not kept")
	_, err = x.Resolve(ctx, client.Identity{Project: "p"})
	require.ErrorIs(t, err, client.ErrIncomplete)

	resolves := func(x *client.Index, id client.Identity, want client.Artifact) {
		t.Helper()
		require.EventuallyWithT(t, func(ct *assert.CollectT) {
			a, err := x.Resolve(ctx, id)
			assert.NoError(ct, err)
			assert.Equal(ct, want, a)
		}, 10*time.Second, 20*time.Millisecond)
	}
	caller := c.calling().ID()
	faults := func() uint64 {
		var n uint64
		for _, node := range c.nodes {
			n += c.mn.Faulted(caller, node.ID())
		}
		return n
	}
	// A session the network breaks lets go what it bound, so whether an answer is bound
	// is read of a run the network carried whole between the reader and the registry,
	// made again with a new reader and artifact until one was.
	var (
		first client.Kept
		c1    client.Identity
	)
	for run := 0; ; run++ {
		faulted := faults()
		if run > 0 {
			x.Close()
			x = c.discovered().Index()
		}
		require.Eventually(t, func() bool { return x.Live() > 0 }, 10*time.Second, 10*time.Millisecond,
			"an answer is kept only once a session is live")
		c1 = shop(fmt.Sprintf("c1-%d", run))
		first = c.keepOn(0, c1, content(1, 10))
		resolves(x, c1, first.Artifact)
		var held, live int
		require.Eventually(t, func() bool {
			held, live = x.Held(), x.Live()
			return held == 1 || faults() != faulted
		}, 10*time.Second, 20*time.Millisecond, "kept once a node that heard of it answered")
		if faults() == faulted {
			require.Equal(t, 1, held, "kept once a node that heard of it answered")
			require.NotZero(t, live, "bound to a session on the node that answered")
			break
		}
	}

	other := c.keepOn(1, shop("c2"), content(2, 10))
	resolves(x, shop("c2"), other.Artifact)

	again := c.keepOn(2, c1, content(3, 10))
	require.NotEqual(t, first.CID, again.CID)
	resolves(x, c1, again.Artifact)
	a, err := rpctest.Again(t, func() (client.Artifact, error) { return x.Resolve(ctx, shop("c2")) })
	require.NoError(t, err)
	require.Equal(t, other.Artifact, a)
}

// A FORGOTTEN ARTIFACT IS TOLD NOTHING: a reader that no longer caches an answer
// releases it, and a keep re-pointing it then tells that reader nothing. A session is
// one stream, which ends when the network breaks it: the reader opens another, as the
// test does until one session is told.
func TestAForgottenArtifactIsToldNothing(t *testing.T) {
	c := newCloud(t, 1, holding(3, 2), quick)
	caller, node := c.calling().ID(), c.nodes[0].ID()
	for run := uint64(0); ; run++ {
		faulted := c.mn.Faulted(caller, node)
		err := forgetsOne(t, c, 4*run)
		if err == nil {
			return
		}
		require.NotEqual(t, faulted, c.mn.Faulted(caller, node), "a session the network carried whole ended: %v", err)
		require.True(t, rpctest.SendAgain(err) || errors.Is(err, errUnbound),
			"a session the network broke ends as one to open again, and binds nothing after: %v", err)
	}
}

// errUnbound is an answer read on a session that was not bound to it.
var errUnbound = errors.New("an answer read on the session was not bound to it")

// forgetsOne binds two artifacts on a session, forgets the first, keeps both again,
// and checks the session is told of the second alone. It is what ended the session,
// when it ended before it was told.
func forgetsOne(t *testing.T, c *cloud, seed uint64) error {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c.keepOn(0, shop("c1"), content(seed+1, 10))
	c.keepOn(0, shop("c2"), content(seed+2, 10))

	stream, err := c.at(0).Watch(ctx)
	if err != nil {
		return err
	}
	if !stream.Receive() {
		return stream.Err()
	}
	session := stream.Msg().GetReady().GetSession()
	require.NotEmpty(t, session, "the stream opens with its session")

	for entry, commit := range []string{"c1", "c2"} {
		req := connect.NewRequest(&registryv1.ResolveRequest{Identity: client.WireIdentity(shop(commit))})
		req.Header().Set(protocolcache.SessionHeader, session)
		req.Header().Set(protocolcache.EntryHeader, strconv.Itoa(entry+1))
		res, err := rpctest.Again(t, func() (*connect.Response[registryv1.Artifact], error) { return c.wire(0).Resolve(ctx, req) })
		require.NoError(t, err)
		if !protocolcache.WasBound(res.Header(), nil) {
			return fmt.Errorf("%s: %w", commit, errUnbound)
		}
	}
	require.NoError(t, rpctest.Sent(t, func() error { return c.at(0).Forget(ctx, session, []uint64{1}) }))
	require.NoError(t, rpctest.Sent(t, func() error { return c.at(0).Forget(ctx, "gone", []uint64{2}) }),
		"forgetting on a session that is gone is nothing to do")

	c.keepOn(0, shop("c1"), content(seed+3, 10))
	c.keepOn(0, shop("c2"), content(seed+4, 10))
	for stream.Receive() {
		if changed := stream.Msg().GetChanged(); changed != nil {
			require.Equal(t, []uint64{2}, changed.GetEntries(), "only what the reader still caches")
			return nil
		}
	}
	require.Error(t, stream.Err(), "the session ended without being told")
	return stream.Err()
}

func TestWhatWasNeverKeptIsNotFound(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(3, 2), quick)
	r := c.at(0)
	_, err := c.resolved(0, shop("never"))
	require.ErrorIs(t, err, client.ErrNotFound, "before anything was kept")
	_, err = c.opened(r, unkept(t).String())
	require.ErrorIs(t, err, client.ErrNotFound, "before anything was kept")

	c.keepOn(0, shop("c1"), content(2, 10))
	_, err = c.resolved(0, shop("never"))
	require.ErrorIs(t, err, client.ErrNotFound)
	_, err = c.opened(r, unkept(t).String())
	require.ErrorIs(t, err, client.ErrNotFound)
	_, err = c.opened(heldBy{r}, unkept(t).String())
	require.ErrorIs(t, err, client.ErrNotFound)

	_, err = c.opened(r, "not a cid")
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = r.Resolve(ctx, client.Identity{Project: "p"})
	require.ErrorIs(t, err, client.ErrIncomplete)
	_, err = r.Keep(ctx, client.Identity{Project: "p", Resource: "r"}, client.Limits{}, c.built(nil))
	require.ErrorIs(t, err, client.ErrIncomplete)
	_, err = rpctest.Again(t, func() (*connect.Response[registryv1.Artifact], error) {
		return c.wire(0).Resolve(ctx, connect.NewRequest(&registryv1.ResolveRequest{}))
	})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the node refuses an identity missing a part too")

	noEnvironment := shopIn("", "c1")
	_, err = r.Resolve(ctx, noEnvironment)
	require.ErrorIs(t, err, client.ErrIncomplete, "an artifact no environment built is none")
	_, err = r.Keep(ctx, noEnvironment, client.Limits{}, c.built([]byte("x")))
	require.ErrorIs(t, err, client.ErrIncomplete)
	wired := client.WireIdentity(shop("c1"))
	wired.Environment = ""
	_, err = rpctest.Again(t, func() (*connect.Response[registryv1.Artifact], error) {
		return c.wire(0).Resolve(ctx, connect.NewRequest(&registryv1.ResolveRequest{Identity: wired}))
	})
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "the node refuses one naming no environment")
	require.ErrorContains(t, err, "its environment")
}

// A NODE NEWLY LEADING THE INDEX that has not applied what was written before it led
// says to try again of an artifact it has not heard of: until it has, never kept is
// not its to say. Once it has, it says so.
func TestANewLeaderThatHasNotCaughtUpSaysToTryAgain(t *testing.T) {
	c := &cloud{t: t, mn: peertest.Net(t)}
	in := servicetest.New(t, c.mn)
	m := cmmock.New(holding(1, 1))
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	h := in.For(t, service.Registry)
	groups, ok := service.Get[raft.Groups](h)
	require.True(t, ok)
	caught := &atomic.Bool{}
	s, err := New(openingThrough{Host: h, groups: catchingUp{Groups: groups, caught: caught}}, withTiming(quick))
	require.NoError(t, err)
	in.Start(t, service.Registry, s)
	c.nodes, c.regs = append(c.nodes, in), append(c.regs, s.(*server))
	group, ok := c.regs[0].db.Group().(behind)
	require.True(t, ok, "the index was not opened through the groups given")
	waitFor(t, group.Cluster.Settled, "the index never led and applied what came before it")

	never := &registryv1.ResolveRequest{Identity: client.WireIdentity(shop("never"))}
	_, err = c.wire(0).Resolve(t.Context(), connect.NewRequest(never))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, errUnsettled.Error())

	caught.Store(true)
	_, err = c.wire(0).Resolve(t.Context(), connect.NewRequest(never))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
}

// openingThrough is a node whose services open their raft groups through groups.
type openingThrough struct {
	service.Host
	groups raft.Groups
}

func (h openingThrough) Running() []service.Running {
	return append([]service.Running{{Service: h.groups}}, h.Host.Running()...)
}

// catchingUp opens each group as raft does, behind until caught is set.
type catchingUp struct {
	raft.Groups
	caught *atomic.Bool
}

func (g catchingUp) Group(namespace string, opts ...raft.Option) (raft.Cluster, error) {
	group, err := g.Groups.Group(namespace, opts...)
	if err != nil {
		return nil, err
	}
	return behind{Cluster: group, caught: g.caught}, nil
}

// behind is a group that leads as raft says, and has applied what came before it led
// only once caught is set.
type behind struct {
	raft.Cluster
	caught *atomic.Bool
}

func (b behind) Settled() bool { return b.caught.Load() && b.Cluster.Settled() }

// A node that has not heard of an artifact, and finds no node writing the index to
// ask, says to try again: whether it was ever kept is not its to say alone.
func TestANodeWithNoWriterToAskSaysToTryAgain(t *testing.T) {
	c := newCloud(t, 2, holding(1, 1), quick)
	alone := c.regs[1]
	at := c.wire(1)
	c.nodes[0].Close()
	waitFor(t, func() bool {
		_, err := alone.db.Group().Leader()
		return err != nil
	}, "the node left alone still knew a leader")
	_, err := at.Resolve(t.Context(), connect.NewRequest(&registryv1.ResolveRequest{Identity: client.WireIdentity(shop("never"))}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// A KEEP NAMES its artifact whole, its DAG by its root, the node holding it, and how
// many bytes its files hold: a keep missing any of them, or miscounting, keeps
// nothing.
func TestAKeepNamesItsArtifactItsDAGItsHolderAndItsSize(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(3, 2), quick)
	svc := c.wire(0)
	keep := func(req *registryv1.KeepRequest) error {
		return rpctest.Sent(t, func() error {
			_, err := svc.Keep(ctx, connect.NewRequest(req))
			return err
		})
	}
	s := c.built([]byte("abc"))
	whole := func() *registryv1.KeepRequest {
		return &registryv1.KeepRequest{Identity: client.WireIdentity(shop("c")), Cid: s.CID.String(), Size: s.Size, From: s.From.String()}
	}
	for name, change := range map[string]func(*registryv1.KeepRequest){
		"nothing":           func(r *registryv1.KeepRequest) { *r = registryv1.KeepRequest{} },
		"a part missing":    func(r *registryv1.KeepRequest) { r.Identity = &registryv1.Identity{Project: "p"} },
		"no environment":    func(r *registryv1.KeepRequest) { r.Identity.Environment = "" },
		"no root":           func(r *registryv1.KeepRequest) { r.Cid = "" },
		"a root not a cid":  func(r *registryv1.KeepRequest) { r.Cid = "not a cid" },
		"no holder":         func(r *registryv1.KeepRequest) { r.From = "" },
		"a size miscounted": func(r *registryv1.KeepRequest) { r.Size = s.Size + 1 },
	} {
		req := whole()
		change(req)
		require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(keep(req)), name)
	}
	_, err := c.resolved(0, shop("c"))
	require.ErrorIs(t, err, client.ErrNotFound, "a refused keep names nothing")
	here, err := c.regs[0].local.all(ctx)
	require.NoError(t, err)
	require.Empty(t, here, "a refused keep holds nothing")

	require.NoError(t, keep(whole()))
	k, err := c.resolved(0, shop("c"))
	require.NoError(t, err)
	require.Equal(t, []byte("abc"), c.bytesOf(c.at(0), k.CID))
}

// A KEEP WHOSE DAG CANNOT BE FETCHED, its holder holding none of it, is Unavailable,
// to be sent again, and keeps nothing.
func TestAKeepWhoseDAGCannotBeFetchedKeepsNothing(t *testing.T) {
	ctx := t.Context()
	timing := quick
	timing.Fetch = 300 * time.Millisecond
	c := newCloud(t, 1, holding(1, 1), timing)
	nowhere := c.built(content(3, 600<<10))
	nowhere.CID = unkept(t)
	var err error
	waitFor(t, func() bool {
		_, err = c.at(0).Keep(ctx, shop("c1"), client.Limits{}, nowhere)
		return !rpc.Unreached(err) && !rpc.Lost(err)
	}, "every keep was lost on the way")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	_, err = c.resolved(0, shop("c1"))
	require.ErrorIs(t, err, client.ErrNotFound)
	here, err := c.regs[0].local.all(ctx)
	require.NoError(t, err)
	require.Empty(t, here, "a keep it could not fetch holds nothing")
}

// A KEEP SENT AGAIN keeps the same artifact: it answers as the first did, with the
// time the first kept it, and refuses nothing the first was allowed.
func TestAKeepSentAgainAnswersAsTheFirstDid(t *testing.T) {
	c := newCloud(t, 2, holding(2, 2), quick)
	s := c.built(content(9, 600<<10))
	first, err := c.keepStored(0, shop("c1"), client.Limits{}, s)
	require.NoError(t, err)
	again, err := c.keepStored(1, shop("c1"), client.Limits{}, s)
	require.NoError(t, err)
	require.Equal(t, first.Artifact, again.Artifact, "a keep sent again kept the artifact anew")

	rebuilt := c.built(content(10, 600<<10))
	other, err := c.keepStored(0, shop("c1"), client.Limits{}, rebuilt)
	require.NoError(t, err)
	require.Equal(t, rebuilt.CID.String(), other.CID, "a rebuild of the same commit replaces it")
}

func TestEveryNodeTheRegionAsksForHoldsWhatOneKept(t *testing.T) {
	c := newCloud(t, 3, holding(3, 2), quick)
	b := content(4, 1<<20)
	k := c.keepOn(1, shop("c1"), b)
	require.GreaterOrEqual(t, k.Holders, 2, "a keep returns once as many nodes hold it as the barrier says")
	all := c.desired(k.CID, 3)
	waitFor(t, func() bool { return slices.Equal(c.holders(k.CID), all) }, "not every node took the artifact")
	for i, s := range c.regs {
		waitFor(t, func() bool { return slices.Equal(indexed(t, s, k.CID), all) }, "a node's index never named every holder")
		require.Equal(t, b, c.here(i, k.CID), "node %d", i)
	}
}

func TestOnlyTheNodesRendezvousNamesKeepHolding(t *testing.T) {
	c := newCloud(t, 4, holding(2, 2), quick)
	b := content(5, 600<<10)
	k := c.keepOn(0, shop("c1"), b)
	want := c.desired(k.CID, 2)
	settled := func() bool {
		return slices.Equal(c.holders(k.CID), want) && c.indexedEverywhere(k.CID, want)
	}
	waitFor(t, settled, "the artifact did not end on the nodes rendezvous names")

	// A KEEP AT A NODE NOT NAMED is held there only until the nodes named hold it.
	var o int
	for i, s := range c.regs {
		if !slices.Contains(want, s.self.String()) {
			o = i
			break
		}
	}
	again := c.keepOn(o, shop("c2"), b)
	require.Equal(t, k.CID, again.CID)
	waitFor(t, settled, "the node not named kept holding")
	waitFor(t, func() bool { return blocksLeft(t, c.regs[o]) == 0 }, "the node not named kept the blocks")

	// A READ THROUGH A NODE HOLDING NOTHING is answered from a node that holds it.
	require.Equal(t, b, c.bytesOf(c.at(o), k.CID))
	_, err := c.opened(heldBy{c.at(o)}, k.CID)
	require.ErrorIs(t, err, client.ErrNotFound)
}

func TestARootNoArtifactNamesIsLetGoEverywhere(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, holding(2, 2), quick)
	old := c.keepOn(0, shop("c1"), content(6, 300<<10))
	waitFor(t, func() bool { return len(c.holders(old.CID)) == 2 }, "both nodes never held the first build")

	b := content(7, 300<<10)
	k := c.keepOn(1, shop("c1"), b)
	waitFor(t, func() bool {
		a, err := c.at(0).Resolve(ctx, shop("c1"))
		return err == nil && a.CID == k.CID
	}, "the second build never replaced the first")
	waitFor(t, func() bool { return len(c.holders(old.CID)) == 0 && c.indexedEverywhere(old.CID, nil) },
		"the build nothing names was kept")
	waitFor(t, func() bool { return len(c.holders(k.CID)) == 2 }, "the second build was not held twice")
	oldRoot, err := cid.Decode(old.CID)
	require.NoError(t, err)
	for i, s := range c.regs {
		waitFor(t, func() bool { return collectedAway(t, s, oldRoot) }, "the first build's blocks were never collected")
		require.Equal(t, b, c.here(i, k.CID))
	}
}

// A KEEP THAT STOPPED BEFORE IT WAS RECORDED leaves a root held here that the index
// has not heard of: the node says it holds it, and, no artifact naming it, lets it go.
func TestARootHeldHereThatNoArtifactNamesIsLetGo(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(3, 2), quick)
	s := c.regs[0]
	w := writing(s)
	root := addedBy(t, w, content(8, 600<<10))
	err := s.local.hold(ctx, root)
	w.Release()
	require.NoError(t, err)
	waitFor(t, func() bool {
		held, err := s.local.has(ctx, root)
		return err == nil && !held && blocksLeft(t, s) == 0
	}, "a root nothing names was kept")
	require.Empty(t, indexed(t, s, root.String()))
}

// A NODE'S PINS ARE THE ROOTS IT HOLDS: a pin a crash left with no row is let go of,
// and a row a crash left unpinned is pinned, each at the next verification.
func TestANodesPinsAreSettledWithTheRootsItHolds(t *testing.T) {
	ctx := t.Context()
	timing := quick
	timing.Repair = time.Hour
	c := newCloud(t, 1, holding(1, 1), timing)
	s := c.regs[0]
	k := c.keepOn(0, shop("c1"), content(41, 600<<10))
	root, err := cid.Decode(k.CID)
	require.NoError(t, err)

	w := writing(s)
	stray := addedBy(t, w, content(42, 600<<10))
	require.NoError(t, w.Pin(ctx, heldPin, stray, peer.Tree))
	require.NoError(t, s.blocks.pins.Unpin(ctx, heldPin, root))

	_, err = s.repair(ctx, true)
	require.NoError(t, err)
	pinned, err := s.blocks.pins.Pinned(ctx, heldPin, stray)
	require.NoError(t, err)
	require.False(t, pinned, "a pin no root held here names was kept")
	pinned, err = s.blocks.pins.Pinned(ctx, heldPin, root)
	require.NoError(t, err)
	require.True(t, pinned, "a root held here was left unpinned")
	require.True(t, collectedAway(t, s, stray))
	require.False(t, collectedAway(t, s, root))
}

// What a node holds is what it says it holds itself: an index that stopped naming it
// is told again, and its blocks are never swept meanwhile.
func TestANodeKeepsWhatItHoldsWhateverItsIndexSays(t *testing.T) {
	ctx := t.Context()
	timing := quick
	timing.Repair = time.Hour
	c := newCloud(t, 1, holding(3, 2), timing)
	s := c.regs[0]
	b := content(9, 600<<10)
	k := c.keepOn(0, shop("c1"), b)
	require.NoError(t, s.index.hold(ctx, k.CID, s.self.String(), false))
	waitFor(t, func() bool { return slices.Contains(indexed(t, s, k.CID), s.self.String()) }, "the index was never told again")
	collected(t, s)
	require.Equal(t, b, c.here(0, k.CID))
}

// A node the index names as holding what it does not hold is unnamed by that node.
func TestANodeNamedAsHoldingWhatItDoesNotIsUnnamed(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, holding(1, 1), quick)
	k := c.keepOn(0, shop("c1"), content(10, 300<<10))
	want := c.desired(k.CID, 1)
	waitFor(t, func() bool { return slices.Equal(c.holders(k.CID), want) }, "the artifact never settled on its one node")
	var other string
	for _, s := range c.regs {
		if s.self.String() != want[0] {
			other = s.self.String()
		}
	}
	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := c.wire(0).Held(ctx, connect.NewRequest(&registryv1.HeldRequest{Cid: k.CID, Holder: other, Held: true}))
		return err
	}))
	for _, s := range c.regs {
		waitFor(t, func() bool { return slices.Equal(indexed(t, s, k.CID), want) }, "the node named wrongly never said so")
	}
}

func TestABlockThatRottedIsFetchedAgain(t *testing.T) {
	ctx := t.Context()
	timing := quick
	timing.Verify = 100 * time.Millisecond
	c := newCloud(t, 2, holding(2, 2), timing)
	b := content(11, 600<<10)
	k := c.keepOn(0, shop("c1"), b)
	waitFor(t, func() bool { return len(c.holders(k.CID)) == 2 }, "both nodes never held the artifact")

	s := c.regs[1]
	root, err := cid.Decode(k.CID)
	require.NoError(t, err)
	top, err := s.blocks.dag.BlockStore().Get(ctx, root)
	require.NoError(t, err)
	links, err := linksOf(root, top.RawData())
	require.NoError(t, err)
	require.NotEmpty(t, links, "an artifact this size is more than one block")
	rotted, err := blockformat.NewBlockWithCid([]byte("rotted"), links[0])
	require.NoError(t, err)
	require.NoError(t, s.blocks.dag.BlockStore().DeleteBlock(ctx, links[0]))
	require.NoError(t, s.blocks.dag.BlockStore().Put(ctx, rotted))

	waitFor(t, func() bool {
		got, err := s.blocks.dag.BlockStore().Get(ctx, links[0])
		if err != nil || bytes.Equal(got.RawData(), rotted.RawData()) {
			return false
		}
		held, err := s.local.has(ctx, root)
		return err == nil && held
	}, "the rotted block was never fetched again")
	require.Equal(t, b, c.here(1, k.CID))
}

// A BLOCK THAT WENT MISSING IS FETCHED AGAIN: verifying what it holds, a node finds
// the hole and fills it from another holder.
func TestABlockThatWentMissingIsFetchedAgain(t *testing.T) {
	ctx := t.Context()
	timing := quick
	timing.Verify = 100 * time.Millisecond
	c := newCloud(t, 2, holding(2, 2), timing)
	b := content(14, 600<<10)
	k := c.keepOn(0, shop("c1"), b)
	waitFor(t, func() bool { return len(c.holders(k.CID)) == 2 }, "both nodes never held the artifact")

	s := c.regs[1]
	root, err := cid.Decode(k.CID)
	require.NoError(t, err)
	top, err := s.blocks.dag.BlockStore().Get(ctx, root)
	require.NoError(t, err)
	links, err := linksOf(root, top.RawData())
	require.NoError(t, err)
	require.NotEmpty(t, links, "an artifact this size is more than one block")
	require.NoError(t, s.blocks.dag.BlockStore().DeleteBlock(ctx, links[0]))

	waitFor(t, func() bool {
		has, err := s.blocks.dag.BlockStore().Has(ctx, links[0])
		return err == nil && has
	}, "the missing block was never fetched again")
	require.Equal(t, b, c.here(1, k.CID))
}

// A COLLECTION THAT CANNOT READ A ROOT PINNED DELETES NOTHING: a block its codec
// cannot decode might link to anything, so nothing can be called unreached. A root
// pinned that is not here reaches nothing, and what no pin reaches goes.
func TestACollectionThatCannotReadAPinnedRootDeletesNothing(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	s := c.regs[0]
	b := content(15, 600<<10)
	k := c.keepOn(0, shop("c1"), b)

	garbage := []byte("not a dag-pb node")
	sum, err := multihash.Sum(garbage, multihash.SHA2_256, -1)
	require.NoError(t, err)
	broken := cid.NewCidV1(cid.DagProtobuf, sum)
	blk, err := blockformat.NewBlockWithCid(garbage, broken)
	require.NoError(t, err)

	pins := s.blocks.pins
	w := writing(s)
	require.NoError(t, w.WriteBlock(ctx, blk))
	require.NoError(t, w.Pin(ctx, "broken", broken, peer.Tree))
	require.NoError(t, w.Pin(ctx, "missing", unkept(t), peer.Tree))
	plain := writing(s)
	stray := addedBy(t, plain, content(16, 600<<10))
	plain.Release()

	before := blocksHere(t, s)
	_, err = s.blocks.node.Collect(ctx)
	require.Error(t, err)
	require.Equal(t, before, blocksHere(t, s), "nothing was deleted")
	_, err = s.blocks.complete(ctx, broken)
	require.Error(t, err, "a block its codec cannot decode is not a complete root")
	leaf, err := linksOf(cid.NewCidV1(cid.Raw, sum), garbage)
	require.NoError(t, err)
	require.Empty(t, leaf, "a raw leaf links to nothing, whatever its bytes")

	require.NoError(t, pins.Unpin(ctx, "broken", broken))
	require.True(t, collectedAway(t, s, broken), "a block no pin reaches goes")
	require.True(t, collectedAway(t, s, stray))
	require.Equal(t, b, c.here(0, k.CID))
}

// A HOLDER THAT LOST ITS BLOCKS FORWARDS A READ to a holder that still has them, and
// a read of its own copy alone is not found. A root every holder lost is not found
// anywhere, from a node that never held it too.
func TestAReadALostCopyCannotAnswerIsForwarded(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 3, holding(2, 2), quick)
	b := content(12, 600<<10)
	k := c.keepOn(0, shop("c1"), b)
	holders := c.desired(k.CID, 2)
	waitFor(t, func() bool {
		return slices.Equal(c.holders(k.CID), holders) && c.indexedEverywhere(k.CID, holders)
	}, "the nodes rendezvous names never alone held the artifact")
	root, err := cid.Decode(k.CID)
	require.NoError(t, err)
	var held []int
	away := -1
	for i, s := range c.regs {
		if slices.Contains(holders, s.self.String()) {
			held = append(held, i)
		} else {
			away = i
		}
	}
	require.Len(t, held, 2)
	require.NotEqual(t, -1, away)

	lost := c.regs[held[0]]
	require.NoError(t, lost.blocks.dag.BlockStore().DeleteBlock(ctx, root))
	require.Equal(t, b, c.bytesOf(c.at(held[0]), k.CID), "read from the holder that still has it")
	_, err = c.opened(heldBy{c.at(held[0])}, k.CID)
	require.ErrorIs(t, err, client.ErrNotFound)
	_, err = c.opened(heldBy{c.at(away)}, k.CID)
	require.ErrorIs(t, err, client.ErrNotFound, "a node that never held it has no copy of its own")

	other := c.regs[held[1]].blocks.dag.BlockStore()
	top, err := other.Get(ctx, root)
	require.NoError(t, err)
	links, err := linksOf(root, top.RawData())
	require.NoError(t, err)
	require.NotEmpty(t, links, "an artifact this size is more than one block")
	require.NoError(t, other.DeleteBlock(ctx, links[len(links)-1]))
	r, err := c.at(held[1]).Here(ctx, k.CID)
	if err == nil {
		_, err = io.ReadAll(r)
		r.Close()
	}
	require.Error(t, err, "a copy missing a block fails its read rather than ending short")

	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	gone, err := libp2ppeer.IDFromPrivateKey(key)
	require.NoError(t, err)
	c.held(away, &registryv1.HeldRequest{Cid: k.CID, Holder: gone.String(), Held: true})
	waitFor(t, func() bool { return slices.Contains(indexed(t, c.regs[away], k.CID), gone.String()) },
		"the index never named the holder long gone")

	require.NoError(t, other.DeleteBlock(ctx, root))
	rpc.SetRetry(c.regs[away].h.Peer(), rpc.Retry{For: 300 * time.Millisecond})
	_, err = c.opened(c.at(away), k.CID)
	require.ErrorIs(t, err, client.ErrNotFound, "every holder named, the one long gone last, is tried")
}

// stalling is a registry node holding b that cannot answer a read until it was
// asked once before.
type stalling struct {
	registryv1connect.UnimplementedRegistryServiceHandler
	b     []byte
	asked atomic.Int32
}

func (s *stalling) Read(_ context.Context, _ *connect.Request[registryv1.ReadRequest], stream *connect.ServerStream[registryv1.ReadResponse]) error {
	if s.asked.Add(1) == 1 {
		return connect.NewError(connect.CodeUnavailable, errors.New("not yet"))
	}
	return stream.Send(&registryv1.ReadResponse{Chunk: s.b})
}

// A HOLDER A FORWARDED READ CANNOT REACH YET is asked again while the node's retry
// lasts, rather than the read answered not found: its copy may be the only one.
func TestAHolderThatCannotAnswerYetIsAskedAgain(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 1, holding(1, 1), quick)
	b := content(18, 10)
	k := c.keepOn(0, shop("c1"), b)
	root, err := cid.Decode(k.CID)
	require.NoError(t, err)
	require.NoError(t, c.regs[0].blocks.dag.BlockStore().DeleteBlock(ctx, root))

	holder := servicetest.New(t, c.mn, c.nodes...)
	mux := http.NewServeMux()
	mux.Handle(registryv1connect.NewRegistryServiceHandler(&stalling{b: b}, codec.Option()))
	srv, err := rpc.Listen(ctx, holder.Host(), client.Protocol, mux)
	require.NoError(t, err)
	t.Cleanup(func() { srv.Close() })
	require.NoError(t, rpctest.Sent(t, func() error {
		_, err := c.wire(0).Held(ctx, connect.NewRequest(&registryv1.HeldRequest{Cid: k.CID, Holder: holder.ID().String(), Held: true}))
		return err
	}))
	waitFor(t, func() bool { return slices.Contains(indexed(t, c.regs[0], k.CID), holder.ID().String()) },
		"the index never named the holder")
	// The node asks again as a node does, for longer than the moment a test node is
	// given, which a stream the network broke would spend.
	rpc.SetRetry(c.regs[0].h.Peer(), rpc.Retry{})
	require.Equal(t, b, c.bytesOf(c.at(0), k.CID))
}

// AN INDEX WRITE SAYS WHETHER TO TRY AGAIN: one that found this node not writing, as
// musql or as raft says it, is Unavailable, one past its environment's size
// ResourceExhausted, anything else Internal.
func TestAnIndexWriteSaysWhetherToTryAgain(t *testing.T) {
	require.NoError(t, written(nil))
	for _, moved := range []error{replication.ErrNotWriter, raft.ErrNotLeader, raft.ErrLeadershipLost, raft.ErrFrozen, raft.ErrShutdown} {
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(written(fmt.Errorf("index: %w", moved))), "%v", moved)
	}
	require.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(written(fmt.Errorf("%w: past its 1KiB", client.ErrOverSize))))
	require.Equal(t, connect.CodeInternal, connect.CodeOf(written(errors.New("disk full"))))
}

// A KEEP REFUSED AFTER ITS FETCH leaves nothing pinned: the node's collector takes
// what it fetched.
func TestAKeepRefusedAfterItsFetchLeavesNoBlocks(t *testing.T) {
	c := newCloud(t, 1, holding(3, 2), quick)
	s := c.built(content(12, 3*client.ChunkSize))
	s.Size++
	_, err := c.keepStored(0, shop("c1"), client.Limits{}, s)
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	waitFor(t, func() bool { return blocksLeft(t, c.regs[0]) == 0 }, "what the refused keep fetched was never collected")
}

func TestAKeepHeldByTooFewIsOneToTryAgain(t *testing.T) {
	timing := quick
	timing.Keep = 200 * time.Millisecond
	c := newCloud(t, 1, holding(3, 2), timing)
	n, err := c.regs[0].await(t.Context(), unkept(t).String())
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.Zero(t, n)
}

// A keep reaching a node while the index has no leader waits for one, with what it
// fetched here. The node closed is the one shown leading as it was closed, and the
// keep goes to another.
func TestAKeepWaitsOutAnIndexWithNoLeader(t *testing.T) {
	c := newCloud(t, 3, holding(1, 1), quick)
	closed, _ := c.closeLeader()
	f := (closed + 1) % len(c.regs)
	rpc.SetRetry(c.regs[f].h.Peer(), rpc.Retry{For: time.Minute})
	k, err := c.keepAt(f, shop("c1"), client.Limits{}, content(16, 10))
	require.NoError(t, err)
	got, err := c.resolved(f, shop("c1"))
	require.NoError(t, err)
	require.Equal(t, k.CID, got.CID)
}

// One that waited as long as a client waits and found no leader is refused, to be
// tried again, and what it fetched is let go. Of two nodes, the one left once the
// leader is closed can never lead: it is shown still in the term the closed node led
// in, so it led in none since, and a cloud where it is not is made again.
func TestAKeepNoIndexRecordsIsRefusedAndLetGo(t *testing.T) {
	timing := quick
	timing.Verify = 100 * time.Millisecond
	var c *cloud
	left := -1
	for attempt := 0; left < 0; attempt++ {
		require.Less(t, attempt, 5, "no cloud's leader was closed with the other node still in its term")
		c = newCloud(t, 2, holding(1, 1), timing)
		closed, term := c.closeLeader()
		if now, ok := c.term(1 - closed); ok && now == term {
			left = 1 - closed
		}
	}
	f := c.regs[left]
	at := c.at(left)
	rpc.SetRetry(f.h.Peer(), rpc.Retry{For: 300 * time.Millisecond})
	// How long the answer took says the node waited only of a keep the network carried
	// whole, so the keep is sent again until one was.
	node := c.nodes[left].ID()
	faults := func() uint64 {
		return c.mn.Faulted(c.calling().ID(), node) + c.mn.Faulted(node, c.deploys.ID())
	}
	s := c.built(content(17, 10))
	for {
		faulted := faults()
		started := time.Now()
		_, err := at.Keep(t.Context(), shop("c1"), client.Limits{}, s)
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
		if faults() == faulted {
			require.GreaterOrEqual(t, time.Since(started), 300*time.Millisecond, "it waited for a leader")
			break
		}
	}
	waitFor(t, func() bool { return blocksLeft(t, f) == 0 }, "what the keep fetched was never collected")
}

func TestAKeepWithoutTheRegionsSettingsIsUnavailable(t *testing.T) {
	ctx := t.Context()
	c := &cloud{t: t, mn: peertest.Net(t)}
	in := servicetest.New(t, c.mn)
	m := cmmock.New(holding(3, 2))
	m.Fail(errors.New("cm is down"))
	in.Start(t, service.CM, m.On(in.For(t, service.CM)))
	s, err := New(in.For(t, service.Registry), withTiming(quick))
	require.NoError(t, err)
	in.Start(t, service.Registry, s)
	c.nodes, c.regs = append(c.nodes, in), append(c.regs, s.(*server))
	c.settle()

	_, err = c.at(0).Keep(ctx, shop("c1"), client.Limits{}, c.built([]byte("x")))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	again, err := c.regs[0].repair(ctx, false)
	require.False(t, again)
	require.ErrorContains(t, err, "settings")
}

// Record and Held are the index's writes, sent on to the node writing it from any
// other, and refused when what they name is not a cid or a peer. Who leads may move at
// any step, so each step that needs a node not leading is run on one proven not to
// have led while it ran.
func TestTheIndexIsWrittenFromAnyNode(t *testing.T) {
	ctx := t.Context()
	c := newCloud(t, 2, holding(2, 2), quick)
	k := c.keepOn(0, shop("c1"), content(15, 10))
	wires := []registryv1connect.RegistryServiceClient{c.wire(0), c.wire(1)}
	holder := c.regs[0].self.String()
	stranger := c.calling().ID().String()

	record := func(i int, req *connect.Request[registryv1.RecordRequest]) error {
		_, err := wires[i].Record(ctx, req)
		return err
	}
	held := func(i int, req *registryv1.HeldRequest) error {
		_, err := wires[i].Held(ctx, connect.NewRequest(req))
		return err
	}
	a := client.Artifact{Identity: shop("c9"), CID: k.CID, Size: k.Size, Kept: time.UnixMilli(1700000000000)}
	for i := range wires {
		for name, call := range map[string]func() error{
			"a holder that is no peer": func() error {
				return record(i, connect.NewRequest(&registryv1.RecordRequest{Artifact: client.WireArtifact(a), Holder: "nobody"}))
			},
			"an artifact naming no bytes": func() error {
				return record(i, connect.NewRequest(&registryv1.RecordRequest{
					Artifact: &registryv1.Artifact{Identity: client.WireIdentity(shop("c9"))}, Holder: holder,
				}))
			},
			"a root that is no cid": func() error {
				return held(i, &registryv1.HeldRequest{Cid: "nothing", Holder: holder, Held: true})
			},
			"a holder of a root that is no peer": func() error {
				return held(i, &registryv1.HeldRequest{Cid: k.CID, Holder: "nobody", Held: true})
			},
		} {
			require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(rpctest.Sent(t, call)), "node %d: %s", i, name)
		}
	}

	sent := a
	sent.Identity = shop("c8")
	err := c.onFollower(func(i int) error {
		return record(i, raftsql.Sent(&registryv1.RecordRequest{Artifact: client.WireArtifact(sent), Holder: holder}))
	})
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a write sent on to a node that does not lead is tried again")
	err = c.throughFollower(func(i int) error {
		_, err := wires[i].Resolve(ctx, connect.NewRequest(&registryv1.ResolveRequest{Identity: client.WireIdentity(shop("never"))}))
		return err
	})
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "the node writing the index has not heard of it either")

	require.NoError(t, c.throughFollower(func(i int) error {
		return record(i, connect.NewRequest(&registryv1.RecordRequest{Artifact: client.WireArtifact(a), Holder: holder}))
	}))
	var got client.Artifact
	require.NoError(t, c.throughFollower(func(i int) (err error) {
		got, err = c.at(i).Resolve(ctx, shop("c9"))
		return err
	}), "a follower resolves what was written, from the node writing the index if not yet its own")
	require.Equal(t, a, got)
	for i, s := range c.regs {
		waitFor(t, func() bool {
			got, err = s.index.resolve(ctx, shop("c9"))
			return err == nil
		}, "a node's index never had what was written")
		require.Equal(t, a, got, "node %d", i)
	}

	require.NoError(t, c.throughFollower(func(i int) error {
		return held(i, &registryv1.HeldRequest{Cid: k.CID, Holder: stranger, Held: true})
	}))
	for _, s := range c.regs {
		waitFor(t, func() bool { return slices.Contains(indexed(t, s, k.CID), stranger) }, "a holder marked was never named")
	}
	require.NoError(t, c.throughFollower(func(i int) error {
		return held(i, &registryv1.HeldRequest{Cid: k.CID, Holder: stranger})
	}))
	for _, s := range c.regs {
		waitFor(t, func() bool { return !slices.Contains(indexed(t, s, k.CID), stranger) }, "a holder unmarked was still named")
	}
}

// heard is what one told of the index's changes heard.
type heard struct {
	keys   []string
	resets int
}

func (h *heard) Changed(key string) { h.keys = append(h.keys, key) }
func (h *heard) Reset()             { h.resets++ }

func TestEveryOneToldOfTheIndexHearsEachChange(t *testing.T) {
	a, b := &heard{}, &heard{}
	all := told{a, b}
	all.Changed(artifactKey(shop("c1")))
	all.Reset()
	for _, h := range []*heard{a, b} {
		require.Equal(t, []string{"artifact/" + shop("c1").Project + "/prod/" + shop("c1").Resource + "/c1"}, h.keys)
		require.Equal(t, 1, h.resets)
	}
}

// A RESET OF THE INDEX IS A CHANGE to whoever waits on one: what it held may be
// anything now.
func TestAResetOfTheIndexWakesWhoeverWaitsOnAChange(t *testing.T) {
	s := newSignal()
	changed := s.next()
	s.Reset()
	select {
	case <-changed:
	default:
		t.Fatal("a reset woke no one waiting on a change")
	}
}

// A REGISTRY'S INDEX IS ON ITS NODE'S RAFT GROUPS: on a node that opens none it
// refuses to start, rather than keep what nothing indexes.
func TestARegistryOnANodeWithNoRaftGroupsDoesNotStart(t *testing.T) {
	p := peertest.Net(t).Mock(t.Context())
	t.Cleanup(p.Close)
	h, err := service.On(p, "test").Host(service.Registry)
	require.NoError(t, err)
	s, err := New(h)
	require.NoError(t, err)
	require.ErrorContains(t, s.Start(t.Context()), "opens no raft groups")
}

func TestTheRegistryWaitsOnlyPositiveTimes(t *testing.T) {
	_, err := New(nil, withTiming(Timing{Repair: time.Second}))
	require.Error(t, err)
}

func TestAClosedRegistryKeepsNothing(t *testing.T) {
	c := newCloud(t, 1, holding(3, 2), quick)
	s := c.regs[0]
	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "a registry closes once")
	_, err := handler{s}.Keep(t.Context(), nil)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}
