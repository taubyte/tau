package client

import (
	"context"
	"fmt"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
)

// maxConnections bounds the streams a client keeps to plm nodes; one push is one
// call.
const maxConnections = 4

// Client is plm as a client on a node reaches it: the plm nodes the node's discovery
// finds.
type Client struct{ node taupeer.Node }

// New is plm as a client on n reaches it.
func New(n taupeer.Node) *Client { return &Client{node: n} }

// Builds is plm's jobs on the plm nodes discovery finds, waited for while none is.
func (c *Client) Builds() *Builds {
	return c.over(discovery.Find(c.node, Protocol))
}

// Others is plm's jobs on the plm nodes other than this one: what a plm node that
// answers locally first asks elsewhere. It does not wait for one, since a cloud with
// one plm node has no other to wait for.
func (c *Client) Others() *Builds { return c.over(others{node: c.node}) }

// At is plm's jobs on the plm node id.
func (c *Client) At(id peer.ID) *Builds { return c.over(discovery.Static(id)) }

func (c *Client) over(r discovery.Resolver) *Builds {
	return &Builds{pool: newPool(c.node.Host(), r, Protocol, maxConnections), retry: rpc.RetryOf(c.node)}
}

// others is the plm nodes the node's discovery finds, the node itself left out.
type others struct{ node taupeer.Node }

var _ discovery.Resolver = others{}

func (o others) Known() []peer.ID { return service.Serving(o.node, Protocol) }

func (o others) Any(ctx context.Context) (peer.ID, error) {
	peers, err := o.Peers(ctx, 1)
	if err != nil {
		return "", err
	}
	return peers[0], nil
}

func (o others) Peers(_ context.Context, want int) ([]peer.ID, error) {
	known := o.Known()
	if len(known) == 0 {
		return nil, fmt.Errorf("%w: no other node serves %s", discovery.ErrNoPeers, Protocol)
	}
	if want > 0 && len(known) > want {
		known = known[:want]
	}
	return known, nil
}

// Failed does nothing: the node's own resolver is what quarantines a peer that
// failed, and this one asks it afresh every time.
func (others) Failed(peer.ID) {}
