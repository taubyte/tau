package service

import (
	"errors"
	"fmt"
)

// ErrNotShipped is a service a catalog does not make.
var ErrNotShipped = errors.New("service: not shipped")

// Shipped is every service a binary can run, in the order a node starts them:
// what each says of itself before one exists, and one made on its node's host for
// each that the node's config names. A node makes no service it does not run.
type Shipped interface {
	// Descriptors is every service's, in start order.
	Descriptors() []Descriptor

	// New makes the service of that name on h; ErrNotShipped for one it does not
	// ship.
	New(name string, h Host) (Service, error)
}

// Maker makes one service on the host of the node it runs on.
type Maker interface {
	Descriptor() Descriptor
	New(h Host) (Service, error)
}

// Makers is a catalog in start order, of what a composer other than a binary
// makes: a test's own services.
type Makers []Maker

var _ Shipped = Makers(nil)

func (m Makers) Descriptors() []Descriptor {
	out := make([]Descriptor, 0, len(m))
	for _, mk := range m {
		if mk == nil {
			out = append(out, Descriptor{})
			continue
		}
		out = append(out, mk.Descriptor())
	}
	return out
}

func (m Makers) New(name string, h Host) (Service, error) {
	for _, mk := range m {
		if mk != nil && mk.Descriptor().Name == name {
			return mk.New(h)
		}
	}
	return nil, fmt.Errorf("%w: %q", ErrNotShipped, name)
}
