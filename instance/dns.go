package instance

// catalog is every public service a node of this composition can run, by name, for
// dns to answer `<service>.<zone>` with. A private service's name is not one:
// nothing outside the cloud reaches it.
type catalog struct{ n *Instance }

func (c catalog) PublicServices() []string { return c.n.ships.public() }
