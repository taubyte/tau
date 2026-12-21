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

// HostConfigOn is what h's instance says of the cloud's zone and its `cm:` keys.
func HostConfigOn(h service.Host) (HostConfig, error) {
	var at HostConfig
	err := h.Config(&at)
	return at, err
}

// ClientOn is the certificates a service on h serves its public listener with: a
// client of the cm nodes h's discovery finds, its own first. Nil in a cloud that
// issues none.
func ClientOn(h service.Host) (*Client, error) {
	at, err := HostConfigOn(h)
	if err != nil || !at.CM.Certificate.ACME.Enabled {
		return nil, err
	}
	if at.CloudFqdn == "" {
		return nil, ErrNoZone
	}
	cfg := at.CM
	cfg.Certificate.Zone = at.CloudFqdn
	cfg.Certificate.Services = service.Zone(h.Cloud())
	return NewClient(h.Peer().Host(), On(h), cfg, WithLogger(clientLog.Warnf))
}

// ErrIssuesNone is a handshake for a public service's name in a cloud that issues no
// certificate.
var ErrIssuesNone = errors.New("cm: this cloud issues no certificate")

// Named is the certificate a public service answers a handshake for its own name
// with, <name>.tau.<cloud>: the cloud's, from a cm client of its own, or none in a
// cloud that issues none.
type Named struct{ certs *Client }

// NamedOn is the certificates for the public service on h.
func NamedOn(h service.Host) (*Named, error) {
	certs, err := ClientOn(h)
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

// ChallengesOn is h's node's copy of the cloud's DNS-01 values: what its dns server
// answers while a certificate is proved, and where a client presents them. Nil in a
// cloud that issues none. The copy is in memory, replicated between the nodes
// holding one over cm's topic and pulled from cm's nodes (pkg/cache.Replicated);
// a cm node serves the others its copy (Challenges.Serve).
func ChallengesOn(ctx context.Context, h service.Host) (*Challenges, error) {
	at, err := HostConfigOn(h)
	if err != nil || !at.CM.Certificate.ACME.Enabled {
		return nil, err
	}
	life, cancel := context.WithCancel(context.Background())
	copies := pkgcache.NewCopies()
	links, err := pkgcache.Linked(life, h.Peer(), Protocol, h, copies)
	if err != nil {
		cancel()
		return nil, err
	}
	replica, err := pkgcache.Replicate(ctx, pkgcache.Replica{Name: ChallengeCache, Self: h.Peer().ID().String(), Links: links, Clock: h})
	if err != nil {
		cancel()
		return nil, err
	}
	copies.Hold(replica)
	c, err := ChallengesIn(ctx, replica, h.Now)
	if err != nil {
		replica.Close()
		cancel()
		return nil, err
	}
	c.copies = copies
	c.also = []io.Closer{replica, closer(func() error { cancel(); return nil })}
	return c, nil
}
