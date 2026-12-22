package instance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/peer"
)

// A node runs, of the services its composer ships, those its config names, by the
// names they give themselves, and makes no other: the binary composes, and nothing
// here names a service (D112).

// Host is what an instance gives each service it runs; see core/service.
type Host = service.Host

// handed is what the services this node can run say of themselves, in the order it
// starts them.
type handed []service.Descriptor

// check refuses a catalog a node cannot run: a service unnamed, or a name given
// twice.
func (s handed) check() error {
	seen := map[string]bool{}
	for _, d := range s {
		if d.Name == "" {
			return errors.New("node: a service needs a name")
		}
		if seen[d.Name] {
			return fmt.Errorf("node: %q is handed twice", d.Name)
		}
		seen[d.Name] = true
	}
	return nil
}

// names is every service's name, in order.
func (s handed) names() []string {
	out := make([]string, 0, len(s))
	for _, d := range s {
		out = append(out, d.Name)
	}
	return out
}

// public is every public service that answers a protocol, by name: what a client
// outside the cloud is told the name of. The gateway answers none, and is reached
// at the names it serves, never its own.
func (s handed) public() []string {
	var out []string
	for _, d := range s {
		if d.Public && d.Protocol != "" {
			out = append(out, d.Name)
		}
	}
	return out
}

// running is the names a node runs when its list names none: every one but those
// run only when named.
func (s handed) running() []string {
	var out []string
	for _, d := range s {
		if !d.OnlyNamed {
			out = append(out, d.Name)
		}
	}
	return out
}

// cloudWide is the names of the services whose section every service reads.
func (s handed) cloudWide() []string {
	var out []string
	for _, d := range s {
		if d.CloudWide {
			out = append(out, d.Name)
		}
	}
	return out
}

// startServices makes every service the config names on its host and starts it, in
// the order shipped, so what one reaches beside it when it is made has started.
// Each is closed with the instance, a failed start included.
func (n *Instance) startServices(ctx context.Context) error {
	for _, d := range n.ships {
		if !n.cfg.runs(d.Name) {
			continue
		}
		h, err := n.hostFor(d.Name)
		if err != nil {
			return err
		}
		s, err := n.shipped.New(d.Name, h)
		if err != nil {
			return fmt.Errorf("node: %s: %w", d.Name, err)
		}
		if s == nil || s.Descriptor().Name != d.Name {
			return fmt.Errorf("node: %q is described but not made", d.Name)
		}
		n.addCloser(s)
		if err := s.Start(ctx); err != nil {
			return fmt.Errorf("node: %s: %w", d.Name, err)
		}
		n.provide(d.Name, s)
	}
	return nil
}

// added is one service's view of the instance.
type added struct {
	node *Instance
	name string
	// peer is the node as the service sees it: its scope, keeping what the service
	// keeps apart from every other's. dbs is the databases it opens there.
	peer peer.Node
	dbs  *databases
}

func (a *added) Peer() peer.Node { return a.peer }
func (a *added) Root() string    { return a.node.cfg.Root }
func (a *added) Cloud() string   { return a.node.cfg.Cloud }
func (a *added) Region() string  { return a.node.cfg.Region }
func (a *added) Now() time.Time  { return time.Now() }

// Running is the service's own databases and consensus groups, then every service
// running on the instance.
func (a *added) Running() []service.Running {
	running := a.node.runningNow()
	if a.dbs == nil {
		return running
	}
	return append([]service.Running{{Service: a.dbs}, {Service: groups{n: a.node, peer: a.peer}}}, running...)
}

// hostFor is the host the service named is made on, made on the first ask: the
// node's scope for it, and its databases there, closed after what opened them.
func (n *Instance) hostFor(name string) (*added, error) {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()
	if h, ok := n.hosts[name]; ok {
		return h, nil
	}
	p, err := n.Node.Scope(name)
	if err != nil {
		return nil, fmt.Errorf("node: %s: %w", name, err)
	}
	h := &added{node: n, name: name, peer: p, dbs: newDatabaseSet(p, n.opts.opener)}
	n.addCloser(h.dbs)
	n.hosts[name] = h
	return h, nil
}

// HostOf is this instance as the service named sees it: its scope of the node, the
// services running beside it, and that service's section. A name nothing on this
// node was made for is given no scope: it sees the node's own peer.
func (n *Instance) HostOf(name string) service.Host {
	n.hostsMu.Lock()
	defer n.hostsMu.Unlock()
	if h, ok := n.hosts[name]; ok {
		return h
	}
	return &added{node: n, name: name, peer: n.Node}
}

func (a *added) Config(into any) error { return a.node.cfg.Section(a.name, into) }

func (a *added) Local(id protocol.ID) (service.Service, bool) { return a.node.served.Local(id) }
func (a *added) Serve(id protocol.ID, s service.Service)      { a.node.served.Serve(id, s) }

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
