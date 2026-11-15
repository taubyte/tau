package bus_test

import (
	"errors"
	"testing"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	mocknet "github.com/libp2p/go-libp2p/p2p/net/mock"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/bus"
	"github.com/taubyte/tau/pkg/invoke"
)

// A real gossipsub over one mocknet peer: a *pubsub.Topic is concrete, and a double
// would make "joined once" assert against itself.

// gossiping is a router over one peer. Publishing delivers to this peer's own
// subscriptions, which is the whole of what an attachment needs.
func gossiping(t *testing.T) *pubsub.PubSub {
	t.Helper()

	mn := mocknet.New()
	t.Cleanup(func() { mn.Close() })

	h, err := mn.GenPeer()
	require.NoError(t, err)

	ps, err := pubsub.NewGossipSub(t.Context(), h)
	require.NoError(t, err)
	return ps
}

// joiner is a Gossip double over a real router: it records every join, and can
// fail one or hand back a topic that is already closed.
type joiner struct {
	ps     *pubsub.PubSub
	joined []string

	err error

	// closed hands back a topic nothing can be done with, which is what a
	// subscription racing the node's own shutdown finds.
	closed bool
}

func (j *joiner) Join(topic string, opts ...pubsub.TopicOpt) (*pubsub.Topic, error) {
	j.joined = append(j.joined, topic)
	if j.err != nil {
		return nil, j.err
	}
	joined, err := j.ps.Join(topic, opts...)
	if err != nil {
		return nil, err
	}
	if j.closed {
		joined.Close()
	}
	return joined, nil
}

// publishing is a bus backing over a fresh router.
func publishing(t *testing.T) (*bus.Bus, *joiner) {
	t.Helper()

	gossip := &joiner{ps: gossiping(t)}
	s := bus.New(gossip, "cloud")
	t.Cleanup(func() { s.Close() })
	return s, gossip
}

// on is the grant a guest publishes under; the bus reads only its handle.
func on(handle string) invoke.Grant { return invoke.Grant{Kind: "bus", Handle: handle} }

func TestNoCloudIsAllowed(t *testing.T) {
	gossip := &joiner{ps: gossiping(t)}

	bare := bus.New(gossip, "")
	t.Cleanup(func() { bare.Close() })

	require.NoError(t, bare.Publish(t.Context(), on("shop/prod/QmOrders"), []byte("x")))
	require.Equal(t, []string{"/tau/bus//shop/prod/QmOrders"}, gossip.joined)
}

func TestTheTopicCarriesTheProjectAndDeployment(t *testing.T) {
	mine := bus.Topic("cloud", "shop/prod/QmOrders")
	theirs := bus.Topic("cloud", "other/prod/QmOrders")
	staging := bus.Topic("cloud", "shop/staging/QmOrders")

	require.NotEqual(t, mine, theirs, "two projects")
	require.NotEqual(t, mine, staging, "two deployments of one project")
	require.Equal(t, "/tau/bus/cloud/shop/prod/QmOrders", mine)
}

func TestTheTopicCarriesTheCloud(t *testing.T) {
	require.NotEqual(t,
		bus.Topic("one", "shop/prod/QmOrders"),
		bus.Topic("two", "shop/prod/QmOrders"))
}

func TestTheTopicIsNotTheLabel(t *testing.T) {
	require.NotContains(t, bus.Topic("cloud", "shop/prod/QmOrders"), "orders")
}

func TestATopicIsJoinedOncePerHandle(t *testing.T) {
	s, gossip := publishing(t)
	ctx := t.Context()

	require.NoError(t, s.Publish(ctx, on("shop/prod/QmOrders"), []byte("one")))
	require.NoError(t, s.Publish(ctx, on("shop/prod/QmOrders"), []byte("two")))
	require.Equal(t, []string{"/tau/bus/cloud/shop/prod/QmOrders"}, gossip.joined)

	require.NoError(t, s.Publish(ctx, on("shop/prod/QmOther"), []byte("three")))
	require.Len(t, gossip.joined, 2, "a second handle is a second topic")
}

func TestPublishingNeedsPubSub(t *testing.T) {
	bare := bus.New(nil, "cloud")

	err := bare.Publish(t.Context(), on("shop/prod/QmOrders"), []byte("x"))
	require.ErrorIs(t, err, bus.ErrNoPubSub)
}

func TestAJoinThatFailsCarriesTheHandle(t *testing.T) {
	s, gossip := publishing(t)
	gossip.err = errors.New("the router is shutting down")

	err := s.Publish(t.Context(), on("shop/prod/QmOrders"), []byte("x"))
	require.ErrorContains(t, err, "shutting down")
	require.ErrorContains(t, err, "shop/prod/QmOrders")
}

func TestClosingReleasesTheTopics(t *testing.T) {
	s, gossip := publishing(t)

	require.NoError(t, s.Publish(t.Context(), on("shop/prod/QmOrders"), []byte("x")))
	require.NoError(t, s.Close())
	require.NoError(t, s.Close(), "Close is idempotent")

	require.NoError(t, s.Publish(t.Context(), on("shop/prod/QmOrders"), []byte("x")))
	require.Len(t, gossip.joined, 2)
}

func attaching(t *testing.T) (*bus.Bus, *bus.Bus, *joiner) {
	t.Helper()

	backing, gossip := publishing(t)
	return backing, backing, gossip
}

func TestAnAttachmentGetsWhatTheTierPublishes(t *testing.T) {
	tier, buses, _ := attaching(t)
	ctx := t.Context()

	at, err := buses.Attach(ctx, "shop/prod/QmChat")
	require.NoError(t, err)
	t.Cleanup(func() { at.Close() })

	require.NoError(t, tier.Publish(ctx, on("shop/prod/QmChat"), []byte("hello")))

	message, err := at.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, "hello", string(message))
}

func TestASecondAttachmentGetsItToo(t *testing.T) {
	_, buses, _ := attaching(t)
	ctx := t.Context()

	first, err := buses.Attach(ctx, "shop/prod/QmChat")
	require.NoError(t, err)
	t.Cleanup(func() { first.Close() })

	second, err := buses.Attach(ctx, "shop/prod/QmChat")
	require.NoError(t, err)
	t.Cleanup(func() { second.Close() })

	// The FIRST one publishes, so this also pins that a sender is not excluded.
	require.NoError(t, first.Publish(ctx, []byte("i am here")))

	for i, at := range []bus.Attachment{first, second} {
		message, err := at.Next(ctx)
		require.NoError(t, err, "attachment %d", i)
		require.Equal(t, "i am here", string(message), "attachment %d", i)
	}
}

func TestAttachingDoesNotRejoinTheTopic(t *testing.T) {
	tier, buses, gossip := attaching(t)
	ctx := t.Context()

	for range 3 {
		at, err := buses.Attach(ctx, "shop/prod/QmChat")
		require.NoError(t, err)
		t.Cleanup(func() { at.Close() })
	}
	require.NoError(t, tier.Publish(ctx, on("shop/prod/QmChat"), []byte("x")))

	require.Len(t, gossip.joined, 1, "three attachments and a publish, one joined topic")
}

func TestClosingOneAttachmentLeavesTheOthers(t *testing.T) {
	tier, buses, gossip := attaching(t)
	ctx := t.Context()

	leaving, err := buses.Attach(ctx, "shop/prod/QmChat")
	require.NoError(t, err)
	staying, err := buses.Attach(ctx, "shop/prod/QmChat")
	require.NoError(t, err)
	t.Cleanup(func() { staying.Close() })

	require.NoError(t, leaving.Close())
	require.NoError(t, tier.Publish(ctx, on("shop/prod/QmChat"), []byte("still here")))

	message, err := staying.Next(ctx)
	require.NoError(t, err)
	require.Equal(t, "still here", string(message))
	require.Len(t, gossip.joined, 1, "and the topic was not left")
}

func TestAttachingNeedsPubSub(t *testing.T) {
	bare := bus.New(nil, "cloud")

	_, err := bare.Attach(t.Context(), "shop/prod/QmChat")
	require.ErrorIs(t, err, bus.ErrNoPubSub)
}

func TestASubscriptionThatFailsIsReported(t *testing.T) {
	gossip := &joiner{ps: gossiping(t), closed: true}
	backing := bus.New(gossip, "cloud")

	_, err := backing.Attach(t.Context(), "shop/prod/QmChat")
	require.ErrorContains(t, err, "subscribing")
	require.ErrorContains(t, err, "shop/prod/QmChat")
}

// Every service on a node reaches one bus, joined once; the last to let go leaves
// its topics, and the next to ask gets a new one.
func TestANodesServicesShareOneBus(t *testing.T) {
	node := peertest.Net(t).Mock(t.Context())
	t.Cleanup(node.Close)

	worker, gateway := bus.On(node, "cloud"), bus.On(node, "cloud")
	require.Same(t, worker.Bus, gateway.Bus, "two services, two buses")
	require.NotSame(t, worker.Bus, bus.On(node, "other").Bus, "one cloud's bus carried another's")

	require.NoError(t, worker.Close())
	require.NoError(t, worker.Close(), "released twice")
	require.NoError(t, gateway.Publish(t.Context(), invoke.Grant{Handle: "shop/prod/QmOrders"}, []byte("x")), "the other's bus went with the first")
	require.NoError(t, gateway.Close())
	again := bus.On(node, "cloud")
	t.Cleanup(func() { again.Close() })
	require.NotSame(t, gateway.Bus, again.Bus, "a bus nobody holds was handed out again")
}
