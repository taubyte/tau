package client

import (
	"context"
	"errors"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/protocolcache"
)

// Client is cm as a client on a node reaches it: the cm nodes the node's discovery
// finds, the node itself first when it runs cm.
type Client struct{ node taupeer.Node }

// New is cm as a client on n reaches it.
func New(n taupeer.Node) *Client { return &Client{node: n} }

// Settings is the region's settings, read from the cm discovery names first.
func (c *Client) Settings() *Settings {
	return &Settings{reach: service.Reach(c.node, Protocol, sources{}), now: time.Now}
}

// Domains is cm's domain claims, made of whichever cm node answers.
func (c *Client) Domains() *Domains { return &Domains{connsOf(c.node)} }

// Generated is each deployment's generated domain, assigned by whichever cm node
// answers.
func (c *Client) Generated() *Generated { return &Generated{connsOf(c.node)} }

// Srv is each proxy's SRV id, assigned by whichever cm node answers.
func (c *Client) Srv() *Srv { return &Srv{connsOf(c.node)} }

// Kept is the certificates cm keeps, without their keys, read of whichever cm node
// answers.
func (c *Client) Kept() *Kept { return &Kept{connsOf(c.node)} }

// found is the cm nodes n's discovery finds, n first when it runs cm.
func found(n taupeer.Node) []peer.ID { return discovery.Find(n, Protocol).Known() }

// untilReached runs pass, a call over the cm nodes found, and runs it again as n's
// rpc.Retry says a client waits for a service it cannot reach yet while it reached
// none: none was found, or none it called was reached. A call that reached cm is
// never repeated.
func untilReached(ctx context.Context, n taupeer.Node, pass func() (bool, error)) error {
	var err error
	// Do's own error is the last attempt's, which err holds.
	rpc.RetryOf(n).Do(ctx, func() error {
		var reached bool
		reached, err = pass()
		if reached {
			return nil
		}
		return err
	})
	return err
}

// unreached is a read that reached no cm node: none was found, or none found could
// be dialled or reached.
func unreached(err error) bool {
	return errors.Is(err, ErrNoPeers) || errors.Is(err, protocolcache.ErrUnreached) || rpc.Unreached(err)
}
