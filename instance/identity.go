package instance

import (
	"errors"
	"fmt"
	"io"
)

// What a composer gives a service beside it on the node, such as the identity auth
// admits by, without the node knowing what it is.

// Provider builds a value the service For names reaches beside it, from the node as
// that service sees it, when the node runs that service. A value that can be closed
// is closed with the node.
type Provider interface {
	For() string
	Provide(h Host) (any, error)
}

// WithProvider has the node build p's value once it is made.
func WithProvider(p Provider) Option {
	return func(o *options) error {
		if p == nil {
			return errors.New("node: a nil provider")
		}
		o.providers = append(o.providers, p)
		return nil
	}
}

// openProvided builds what each provider gives the service it is for, when the node
// runs that service.
func (n *Instance) openProvided() error {
	for _, p := range n.opts.providers {
		if !n.cfg.runs(p.For()) {
			continue
		}
		h, err := n.hostFor(p.For())
		if err != nil {
			return err
		}
		v, err := p.Provide(h)
		if err != nil {
			return fmt.Errorf("node: for %s: %w", p.For(), err)
		}
		if v == nil {
			return fmt.Errorf("node: for %s: built nothing", p.For())
		}
		if c, ok := v.(io.Closer); ok {
			n.addCloser(c)
		}
		n.provide("", v)
	}
	return nil
}
