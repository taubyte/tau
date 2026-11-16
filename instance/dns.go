package instance

import "github.com/libp2p/go-libp2p/core/protocol"

// catalog is every public service a node of this composition can run, by name, with
// the protocol discovery finds it by, for dns to answer `<service>.<zone>` with. A
// private service's name is not one: nothing outside the cloud reaches it.
type catalog struct{ n *Instance }

func (c catalog) ServiceProtocols() map[string]protocol.ID { return c.n.ships.public() }
