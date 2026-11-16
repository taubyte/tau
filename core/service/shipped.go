package service

// Shipped is every service a binary can run, in the order a node starts them:
// what each says of itself before one exists, and a new one of each that a node's
// config names. A node makes no service it does not run.
type Shipped interface {
	// Descriptors is every service's, in start order.
	Descriptors() []Descriptor

	// New is a new, unstarted service of that name; nil for one not shipped.
	New(name string) Service
}

// Made is services a composer already made, a test's, handed to a node as they
// are: New answers the one of that name.
type Made []Service

var _ Shipped = Made(nil)

func (m Made) Descriptors() []Descriptor {
	out := make([]Descriptor, 0, len(m))
	for _, s := range m {
		if s == nil {
			out = append(out, Descriptor{})
			continue
		}
		out = append(out, s.Descriptor())
	}
	return out
}

func (m Made) New(name string) Service {
	for _, s := range m {
		if s != nil && s.Descriptor().Name == name {
			return s
		}
	}
	return nil
}
