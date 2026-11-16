package discovery

import (
	"context"
	"time"

	libdisc "github.com/libp2p/go-libp2p/core/discovery"
	"github.com/libp2p/go-libp2p/core/protocol"
)

// namespace is the name a service is published and looked up under: the protocol
// id, written once because a mismatch between the two halves fails silently.
func namespace(id protocol.ID) string { return string(id) }

// Advertise publishes this node as serving id, so that a peer which has never
// connected to it can still find it through routing. It returns immediately
// and republishes in the background until ctx ends.
//
// Connected peers already learn what it serves from identify, so forgetting this is
// invisible until the swarm is too large to be fully connected. It takes an
// Advertiser because a host.Host has no routing: pass the node discovery that
// WithRouting gets on the calling side.
//
// A node advertises as it starts, usually before its routing table holds a peer,
// and that first advertisement fails. A failed one is tried again after
// FirstAdvertiseRetry, twice as long each time it fails again, up to
// LastAdvertiseRetry: libp2p's own loop waits two minutes, all of them unfindable.
func Advertise(ctx context.Context, a libdisc.Advertiser, id protocol.ID, opts ...libdisc.Option) {
	if a == nil || id == "" {
		return
	}
	go func() {
		retry := FirstAdvertiseRetry
		for {
			ttl, err := a.Advertise(ctx, namespace(id), opts...)
			wait := 7 * ttl / 8
			if err != nil {
				wait, retry = retry, min(2*retry, LastAdvertiseRetry)
			} else {
				retry = FirstAdvertiseRetry
			}
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}()
}

// FirstAdvertiseRetry and LastAdvertiseRetry bound how soon a failed advertisement
// is tried again.
const (
	FirstAdvertiseRetry = time.Second
	LastAdvertiseRetry  = 2 * time.Minute
)
