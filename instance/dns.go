package instance

import "github.com/libp2p/go-libp2p/core/protocol"

// catalog is every service a node of this composition can run, by name, with the
// protocol discovery finds it by, for dns to answer `<service>.<zone>` with.
type catalog struct{ n *Instance }

func (c catalog) ServiceProtocols() map[string]protocol.ID { return c.n.ships.protocols() }
