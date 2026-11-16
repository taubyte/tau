package worker

import (
	"context"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/wasm"
	"github.com/taubyte/tau/pkg/specs"
)

// capabilities is what a component's capabilities reach on this node: each one's service,
// or this node's own part, and a bus only where the node runs one.
type capabilities struct {
	wasm.Caches
	wasm.SQL
	wasm.KVs
	wasm.DocumentStores
	wasm.VectorStores
	wasm.Queues
	wasm.Logs
	wasm.Buckets
	wasm.Admitter
	wasm.Channels
	wasm.Authorizers
	wasm.Secrets
	wasm.Inferences
	streams wasm.Streams
	bus     wasm.Streams
}

var _ wasm.Backing = capabilities{}

// ErrNoBus is a bus published to on a node that runs none.
var ErrNoBus = errors.New("worker: this node runs no bus to publish to")

// Publish sends to a bus or a stream by the grant's kind.
func (b capabilities) Publish(ctx context.Context, grant invoke.Grant, message []byte) error {
	if grant.Kind != specs.KindBus {
		return b.streams.Publish(ctx, grant, message)
	}
	if b.bus == nil {
		return fmt.Errorf("%w: %s", ErrNoBus, grant.Label)
	}
	return b.bus.Publish(ctx, grant, message)
}
