package instance

// catalog is every service name a node of this composition can report, for dns to
// answer `<service>.<zone>` with.
type catalog struct{ n *Instance }

func (c catalog) ServiceNames() []string { return c.n.knownServices() }

// knownServices is every name this node was handed.
func (n *Instance) knownServices() []string { return n.ships.names() }
