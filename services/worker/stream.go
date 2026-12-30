package worker

import (
	"context"
	"net"
	"time"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/client"
	"github.com/taubyte/tau/services/worker/engine"
	"github.com/taubyte/tau/services/worker/stream"
)

// The stream backings are services/worker/stream's: the worker decides which invoker
// and vault a publish and a subscription go through. The bus is its node's.

// vaultSecrets reads the secret a stream's credentials were declared as, through the
// worker's vault, read when asked since the backings are built before it is.
type vaultSecrets struct{ node *Service }

func (s vaultSecrets) Secret(ctx context.Context, project, environment, name string) (string, error) {
	return s.node.vault.Secret(ctx, project, environment, name)
}

// streamPublisher backs `taubyte:stream/publisher`, and keeps the consumers that
// deliver a stream on a log to this node's subscribers.
func (n *Service) streamPublisher() (*stream.Publisher, error) {
	publisher, err := stream.NewPublisher(workerSubscribers{node: n}, placed{node: n}, vaultSecrets{node: n})
	if err != nil {
		return nil, err
	}
	n.addCloser(publisher)

	n.subscriptions, err = stream.NewSubscriptions(placed{node: n}, vaultSecrets{node: n})
	if err != nil {
		return nil, err
	}
	return publisher, nil
}

// subscribeEvery is how often a node matches its consumers to the subscribers in the
// deployments it holds.
const subscribeEvery = 2 * time.Second

// subscribe keeps the consumers matched until the node closes, then stops them.
func (n *Service) subscribe(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	defer n.subscriptions.Close()

	tick := time.NewTicker(subscribeEvery)
	defer tick.Stop()
	for {
		n.subscriptions.Reconcile(n.worker.Subscribers(ctx))
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// workerSubscribers reads the worker when asked, since the publisher is built before it.
type workerSubscribers struct{ node *Service }

func (w workerSubscribers) SubscribersOf(ctx context.Context, handle string) ([]engine.Subscriber, error) {
	if w.node.worker == nil {
		return nil, nil
	}
	return w.node.worker.SubscribersOf(ctx, handle)
}

// placed runs a workload through placement, or on this node when it has none. A
// delivery is not run where it was taken: a claim is leader-only and a publish is
// wherever its publisher ran, so either would pile work onto one node.
type placed struct{ node *Service }

func (p placed) Invoke(ctx context.Context, at specs.Address, req *invoke.Request) (*invoke.Response, error) {
	if p.node.workers == nil {
		return p.node.worker.Invoke(ctx, at, req)
	}
	to, err := p.node.placedOf(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.node.workers.Invoke(ctx, to, req)
}

// Conn opens a connection to one of a workload's ports through placement.
func (p placed) Conn(ctx context.Context, at specs.Address, port string) (net.Conn, error) {
	to, err := p.node.placedOf(ctx, at)
	if err != nil {
		return nil, err
	}
	return p.node.workers.Conn(ctx, to, port)
}

// placedOf is at and the workers placement names for it, asked through this node's
// placement client, which keeps the answer until placement says it changed. Nothing
// placed, or placement out of reach, is that error at once.
func (n *Service) placedOf(ctx context.Context, at specs.Address) (client.Placed, error) {
	callee := n.calleeOf(ctx, at)
	ids, err := n.placement.Workers(ctx, callee.Handle, at.Project, at.Environment)
	return client.Placed{Address: at, Workers: ids}, err
}

// calleeOf is at as placement knows it, as a gateway names what it calls: with the
// handle of the resource its deployment holds there, read from the compiled project
// this node's worker holds. A worker holding an instance of it is asked first.
func (n *Service) calleeOf(ctx context.Context, at specs.Address) client.Callee {
	p, _, err := n.worker.At(ctx, manifests.Deployment{Project: at.Project, Environment: at.Environment})
	if err != nil {
		return client.Callee{Address: at}
	}
	return client.CalleeOf(p, at)
}
