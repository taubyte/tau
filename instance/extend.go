package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// A node runs the services its composer hands it, by the names they give
// themselves: the binary composes, and nothing here names a service (D112).

// Host is what an instance gives each service it runs; see core/service.
type Host = service.Host

// Vault is the vault's project secrets, from whichever node runs it.
type Vault interface {
	Secret(ctx context.Context, project, environment, secretID string) (string, error)
	Set(ctx context.Context, project, environment, name string, value []byte) error
	Delete(ctx context.Context, project, environment, name string) error
	List(ctx context.Context, project, environment string) ([]string, error)
}

// named is one service this instance runs, under the name the config gave it.
type named struct {
	name    string
	service service.Service
}

// handed is the services this node was handed, in the order it starts them.
type handed []service.Service

// check refuses a list a node cannot run: a service missing or unnamed, a name
// given twice, or one needing a service the list does not hold.
func (s handed) check() error {
	seen := map[string]bool{}
	for _, svc := range s {
		if svc == nil {
			return errors.New("node: a nil service")
		}
		name := svc.Descriptor().Name
		if name == "" {
			return errors.New("node: a service needs a name")
		}
		if seen[name] {
			return fmt.Errorf("node: %q is handed twice", name)
		}
		seen[name] = true
	}
	for _, svc := range s {
		for _, need := range svc.Descriptor().Needs {
			if !seen[need] {
				return fmt.Errorf("node: %s needs %q, which this node was not handed", svc.Descriptor().Name, need)
			}
		}
	}
	return nil
}

// named is the service called name.
func (s handed) named(name string) (service.Service, bool) {
	for _, svc := range s {
		if svc.Descriptor().Name == name {
			return svc, true
		}
	}
	return nil, false
}

// names is every service's name, in order.
func (s handed) names() []string {
	out := make([]string, 0, len(s))
	for _, svc := range s {
		out = append(out, svc.Descriptor().Name)
	}
	return out
}

// running is the names a node runs when its list names none: every one but those
// run only when named.
func (s handed) running() []string {
	var out []string
	for _, svc := range s {
		if !svc.Descriptor().OnlyNamed {
			out = append(out, svc.Descriptor().Name)
		}
	}
	return out
}

// cloudWide is the names of the services whose section every service reads.
func (s handed) cloudWide() []string {
	var out []string
	for _, svc := range s {
		if svc.Descriptor().CloudWide {
			out = append(out, svc.Descriptor().Name)
		}
	}
	return out
}

// needs is what the service named needs run beside it, and what those need, in order.
func (s handed) needs(name string) []string {
	want := map[string]bool{}
	var walk func(string)
	walk = func(name string) {
		svc, ok := s.named(name)
		if !ok {
			return
		}
		for _, need := range svc.Descriptor().Needs {
			if !want[need] {
				want[need] = true
				walk(need)
			}
		}
	}
	walk(name)
	var out []string
	for _, n := range s.names() {
		if want[n] {
			out = append(out, n)
		}
	}
	return out
}

// startServices starts every service the config names, in its order. Each is closed
// with the instance, a failed start included.
func (n *Instance) startServices(ctx context.Context) error {
	for _, s := range n.services {
		n.addCloser(s.service)
		if err := s.service.Start(ctx, &added{node: n, name: s.name}); err != nil {
			return fmt.Errorf("node: %s: %w", s.name, err)
		}
		n.provide(s.name, s.service)
	}
	return nil
}

// added is one service's view of the instance.
type added struct {
	node *Instance
	name string
}

func (a *added) Peer() peer.Node            { return a.node.Node }
func (a *added) Root() string               { return a.node.cfg.Root }
func (a *added) Running() []service.Running { return a.node.runningNow() }
func (a *added) Cloud() string              { return a.node.cfg.Cloud }
func (a *added) Region() string             { return a.node.cfg.Region }
func (a *added) Now() time.Time             { return time.Now() }

// HostOf is this instance as the service named sees it: its peer, its finder, the
// services running beside it, and that service's section.
func (n *Instance) HostOf(name string) service.Host { return &added{node: n, name: name} }

func (a *added) Config(into any) error { return a.node.cfg.Section(a.name, into) }

func (a *added) Find(id protocol.ID) discovery.Resolver       { return a.node.served.Find(id) }
func (a *added) Local(id protocol.ID) (service.Service, bool) { return a.node.served.Local(id) }
func (a *added) Serve(id protocol.ID, s service.Service)      { a.node.served.Serve(id, s) }

func (a *added) Retry() rpc.Retry { return a.node.served.Retry() }

// Serve says this node serves id with s, ahead of any service it runs for id: how a
// test's composer gives a node a mocked version of a service.
func (n *Instance) Serve(id protocol.ID, s service.Service) { n.served.Serve(id, s) }

// provide adds a running service, under its name, to what the others on this
// instance can Get.
func (n *Instance) provide(name string, handle any) {
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	n.running = append(n.running, service.Running{Name: name, Service: handle})
}

// withdraw takes a handle provide added back out of what the services can Get.
func (n *Instance) withdraw(handle any) {
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	n.running = slices.DeleteFunc(n.running, func(r service.Running) bool { return r.Service == handle })
}

func (n *Instance) runningNow() []service.Running {
	n.runningMu.Lock()
	defer n.runningMu.Unlock()
	return slices.Clone(n.running)
}
