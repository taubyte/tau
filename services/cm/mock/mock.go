// Package mock is cm for tests: the region's settings, which a test sets and changes,
// the certificates it issues, the domain claims it signs and the generated names it
// allocates, answered the way cm answers them. It runs on a test host or a dream
// node, so a service reads it through the same client it reads cm through.
package mock

import (
	"context"
	"net/http"
	"sync"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/proto/codec"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/services/cm/settings"
)

// CM answers the region's settings and the certificates it issues.
type CM struct {
	mu      sync.Mutex
	region  settings.Region
	failing error
	certs   certs
	claims  []string
	zone    string
	held    map[string]string
}

var (
	_ service.Service = (*Node)(nil)
	_ settings.Source = (*CM)(nil)
)

// New is cm answering region.
func New(region settings.Region) *CM {
	return &CM{region: region, held: map[string]string{}, certs: certs{
		watches: protocolcache.NewServer(protocolcache.DefaultLimits, nil),
		issued:  map[string]Issued{}, refused: map[string]string{},
	}}
}

// Set changes the region's settings, as a cloud changing them at runtime would.
func (c *CM) Set(region settings.Region) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.region = region
}

// Fail has every ask answered with err, as a cm that cannot be reached; nil answers
// again.
func (c *CM) Fail(err error) {
	c.mu.Lock()
	c.failing = err
	c.mu.Unlock()
	c.certs.watches.Reset()
}

func (c *CM) Settings(context.Context) (settings.Region, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failing != nil {
		return settings.Region{}, c.failing
	}
	return c.region, nil
}

// Node is the settings c answers as a service of one node: once started, they
// answer on cm's protocol, for readers on other nodes.
type Node struct {
	*CM
	h        service.Host
	listener *rpc.Server
}

// On is c made on the node h is, in cm's place.
func (c *CM) On(h service.Host) *Node { return &Node{CM: c, h: h} }

// Descriptor is the mock's, in cm's place: its settings and nothing else.
var Descriptor = service.Descriptor{Name: service.CM, Protocol: settings.Protocol}

func (n *Node) Descriptor() service.Descriptor { return Descriptor }

func (n *Node) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	settings.Serve(mux, n.CM)
	mux.Handle(cmv1connect.NewCertificateServiceHandler(certificates{c: n.CM}, codec.Option()))
	mux.Handle(cmv1connect.NewDomainServiceHandler(domains{c: n.CM}, codec.Option()))
	mux.Handle(cmv1connect.NewAllocatorServiceHandler(names{c: n.CM}, codec.Option()))
	listener, err := rpc.Listen(ctx, n.h.Peer().Host(), settings.Protocol, mux)
	if err != nil {
		return err
	}
	n.listener = listener
	n.h.Serve(settings.Protocol, n)
	return nil
}

func (n *Node) Close() error {
	n.certs.watches.Close()
	if n.listener != nil {
		return n.listener.Close()
	}
	return nil
}
