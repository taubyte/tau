package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/service"
	pkgcache "github.com/taubyte/tau/pkg/cache"
)

var clientLog = logging.Logger("tau.cm.client")

// Issued is the certificates a public service serves its listener with, in the
// cloud at says, named cloud: from the cm nodes discovery finds, this node first. In
// a cloud that orders none it serves only what is uploaded, and refuses the cloud's
// own names with ErrDisabled. Nil in a cloud with no zone.
func (c *Client) Issued(at HostConfig, cloud string) (*Certificates, error) {
	if at.CloudFqdn == "" {
		if at.CM.Certificate.ACME.Enabled {
			return nil, ErrNoZone
		}
		return nil, nil
	}
	cfg := at.CM
	cfg.Certificate.Zone = at.CloudFqdn
	cfg.Certificate.Services = service.Zone(cloud)
	return c.Certificates(cfg, WithLogger(clientLog.Warnf))
}

// ErrIssuesNone is a handshake for a public service's name in a cloud that issues no
// certificate.
var ErrIssuesNone = errors.New("cm: this cloud issues no certificate")

// Named is the certificate a public service answers a handshake for its own name
// with, <name>.tau.<cloud>: the cloud's, from cm, or none in a cloud that issues
// none.
type Named struct{ certs *Certificates }

// Named is the certificates for a public service in the cloud at says, named
// cloud.
func (c *Client) Named(at HostConfig, cloud string) (*Named, error) {
	if !at.CM.Certificate.ACME.Enabled {
		return &Named{}, nil
	}
	certs, err := c.Issued(at, cloud)
	if err != nil {
		return nil, err
	}
	return &Named{certs: certs}, nil
}

func (n *Named) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if n == nil || n.certs == nil {
		return nil, fmt.Errorf("%w for %s", ErrIssuesNone, hello.ServerName)
	}
	return n.certs.GetCertificate(hello)
}

func (n *Named) Close() error {
	if n == nil || n.certs == nil {
		return nil
	}
	return n.certs.Close()
}

// Challenges is this node's copy of the DNS-01 values of the cloud at says: what
// its dns server answers while a certificate is proved, and where a client
// presents them, stamped by clock. Nil in a cloud that issues none. The copy is in
// memory, replicated between the nodes holding one over cm's topic and pulled from
// cm's nodes (pkg/cache.Replicated); a cm node serves the others its copy
// (Challenges.Copies).
func (c *Client) Challenges(ctx context.Context, at HostConfig, clock pkgcache.Clock) (*Challenges, error) {
	if !at.CM.Certificate.ACME.Enabled {
		return nil, nil
	}
	life, cancel := context.WithCancel(context.Background())
	copies := pkgcache.NewCopies()
	links, err := pkgcache.Linked(life, c.node, Protocol, copies)
	if err != nil {
		cancel()
		return nil, err
	}
	replica, err := pkgcache.Replicate(ctx, pkgcache.Replica{Name: ChallengeCache, Self: c.node.ID().String(), Links: links, Clock: clock})
	if err != nil {
		cancel()
		return nil, err
	}
	copies.Hold(replica)
	ch, err := challengesIn(ctx, replica, clock.Now)
	if err != nil {
		replica.Close()
		cancel()
		return nil, err
	}
	ch.copies = copies
	ch.also = []io.Closer{replica, closer(func() error { cancel(); return nil })}
	return ch, nil
}
