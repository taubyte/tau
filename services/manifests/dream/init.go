// Package dream runs manifests on a peer of an in-process mesh, over a real
// replicated kvdb, so a cloud can show a project published on one node resolving
// on another.
package dream

import (
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/mesh"
	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/services/manifests"
	"github.com/taubyte/tau/services/manifests/client"
)

// Start runs a manifests node on a new peer of m, and answers the peer. The service is
// closed with the mesh, before its peer.
func Start(m *mesh.Mesh) (peer.Node, error) {
	return m.Add(func(node peer.Node) error {
		lone := service.On(node, m.Name())
		h, err := lone.Host(client.Descriptor.Name)
		if err != nil {
			return err
		}
		svc, err := manifests.New(h)
		if err != nil {
			return err
		}
		m.OnClose(svc)
		return lone.Start(m.Context(), client.Descriptor.Name, svc)
	})
}
