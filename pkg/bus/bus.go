// Package bus is a node's buses: gossipsub, each topic joined once and shared by
// every service on the node that publishes to it or attaches a browser to it. Two
// joins of one topic would be two meshes, and a browser would be on the one the
// workload is not, so a service reaches the node's one through On.
package bus

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	pubsub "github.com/libp2p/go-libp2p-pubsub"

	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
)

// key is what a node keeps a cloud's bus under.
type key struct{ cloud string }

// held is a node's bus and how many hold it.
type held struct {
	sync.Mutex
	bus  *Bus
	refs int
}

// Handle is one holder's hold on its node's bus, released by Close: the last
// release leaves the topics.
type Handle struct {
	*Bus
	on   *held
	once sync.Once
}

// On is node's bus for cloud, made by the first service to ask.
func On(node taupeer.Node, cloud string) *Handle {
	on := taupeer.Kept[held](node, key{cloud})
	on.Lock()
	defer on.Unlock()
	if on.bus == nil {
		var gossip Gossip
		if ps := node.Messaging(); ps != nil {
			gossip = ps
		}
		on.bus = New(gossip, cloud)
	}
	on.refs++
	return &Handle{Bus: on.bus, on: on}
}

func (h *Handle) Close() error {
	var err error
	h.once.Do(func() {
		h.on.Lock()
		defer h.on.Unlock()
		h.on.refs--
		if h.on.refs == 0 {
			err = h.on.bus.Close()
			h.on.bus = nil
		}
	})
	return err
}

// Gossip joins a topic.
//
// Anything that can join a topic is one; a node's gossip is.
type Gossip interface {
	Join(topic string, opts ...pubsub.TopicOpt) (*pubsub.Topic, error)
}

// Bus is a bus's backing: gossipsub, one joined topic per handle.
type Bus struct {
	gossip Gossip
	cloud  string

	mu     sync.Mutex
	topics map[string]*pubsub.Topic
}

// ErrNoPubSub is a node asked to publish with no gossip to publish over. It is
// a composition fault: a node running a worker without pubsub can run nothing
// that talks to anything else.
var ErrNoPubSub = errors.New("bus: no pubsub to publish over")

// New is a bus over gossip, which may be nil: a workload reaching a bus is then
// refused on its first message, not at start. The cloud may be empty on a
// development node.
func New(gossip Gossip, cloud string) *Bus {
	return &Bus{gossip: gossip, cloud: cloud}
}

func (s *Bus) Publish(ctx context.Context, grant invoke.Grant, message []byte) error {
	topic, err := s.topic(grant.Handle)
	if err != nil {
		return err
	}
	return topic.Publish(ctx, message)
}

func (s *Bus) topic(handle string) (*pubsub.Topic, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if held, ok := s.topics[handle]; ok {
		return held, nil
	}
	if s.gossip == nil {
		return nil, ErrNoPubSub
	}

	// THE CLOUD IS IN THE NAME, above the handle's own project and
	// deployment. Two clouds sharing a machine, or bridged by a stray peer,
	// must not deliver each other's messages — which is the same reason
	// stats scopes its topic by cloud.
	joined, err := s.gossip.Join(Topic(s.cloud, handle))
	if err != nil {
		return nil, fmt.Errorf("bus: joining the topic for %s: %w", handle, err)
	}

	if s.topics == nil {
		s.topics = map[string]*pubsub.Topic{}
	}
	s.topics[handle] = joined
	return joined, nil
}

// Topic is what goes on the wire: the kind, cloud and the handle (which carries
// project, deployment and id), never the author's label. Exported as a contract:
// anything attaching a browser must listen on exactly this.
func Topic(cloud, handle string) string {
	return strings.Join([]string{"/tau", specs.KindBus, cloud, handle}, "/")
}

// subscribe opens one subscription to the topic a handle names.
//
// ONE PER CALLER AND NOT ONE PER TOPIC. gossipsub delivers to every
// subscription on a joined topic, so a browser attaching gets its own and
// cancelling it touches nobody else's — which is what lets the topic stay
// joined for the life of the node while attachments come and go.
func (s *Bus) subscribe(handle string) (*pubsub.Topic, *pubsub.Subscription, error) {
	topic, err := s.topic(handle)
	if err != nil {
		return nil, nil, err
	}
	sub, err := topic.Subscribe()
	if err != nil {
		return nil, nil, fmt.Errorf("bus: subscribing to the topic for %s: %w", handle, err)
	}
	return topic, sub, nil
}

// Close releases the topics this node joined.
func (s *Bus) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, topic := range s.topics {
		topic.Close()
	}
	s.topics = nil
	return nil
}

// Attachment is one caller's view of one bus: what it publishes reaches everything
// attached, and every message published reaches it.
type Attachment interface {
	Next(ctx context.Context) ([]byte, error)
	Publish(ctx context.Context, message []byte) error
	Close() error
}

// Attach opens one caller's view of the bus handle names, on the topic a workload
// publishing to it reaches.
func (s *Bus) Attach(ctx context.Context, handle string) (Attachment, error) {
	topic, sub, err := s.subscribe(handle)
	if err != nil {
		return nil, err
	}
	return &attachment{topic: topic, sub: sub}, nil
}

// attachment is one browser on one bus.
type attachment struct {
	topic *pubsub.Topic
	sub   *pubsub.Subscription
}

func (a *attachment) Next(ctx context.Context) ([]byte, error) {
	msg, err := a.sub.Next(ctx)
	if err != nil {
		return nil, err
	}
	// THE PAYLOAD AND NOTHING ELSE. A workload publishing to this topic writes
	// the bytes it was given, so a browser has to receive exactly those — an
	// envelope here would be a second wire format for one topic.
	return msg.Data, nil
}

func (a *attachment) Publish(ctx context.Context, message []byte) error {
	return a.topic.Publish(ctx, message)
}

// Close cancels this attachment's subscription and leaves the topic joined, for
// the same reason the topic was joined once.
func (a *attachment) Close() error {
	a.sub.Cancel()
	return nil
}
