package cm

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"

	logging "github.com/ipfs/go-log/v2"

	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	pkgkvdb "github.com/taubyte/tau/pkg/kvdb"
	"github.com/taubyte/tau/services/cm/settings"
)

var clientLog = logging.Logger("tau.cm.client")

func hostConfigOn(h service.Host) (hostConfig, error) {
	var at hostConfig
	err := h.Config(&at)
	return at, err
}

// ClientOn is the certificates a service on h serves its public listener with: a
// client of the cm nodes h's discovery finds, its own first. Nil in a cloud that
// issues none.
func ClientOn(h service.Host) (*Client, error) {
	at, err := hostConfigOn(h)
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
// cloud that issues none. The store is the node's when it shares its databases, and
// otherwise one opened here and closed with the challenges.
func ChallengesOn(ctx context.Context, h service.Host) (*Challenges, error) {
	at, err := hostConfigOn(h)
	if err != nil || !at.CM.Certificate.ACME.Enabled {
		return nil, err
	}
	region := settings.On(h)
	retention := settings.Retention{Source: region, Service: Name}
	also := []io.Closer{region}
	var db kvdb.Instance
	if dbs, ok := service.Get[service.Databases](h); ok {
		db, err = dbs.Database(ChallengeDatabase, retention)
	} else if db, err = pkgkvdb.Open(h.Peer(), ChallengeDatabase, pkgkvdb.WithRetentionFrom(retention, retentionPoll)); err == nil {
		also = append(also, closer(func() error { db.Close(); return nil }))
	}
	if err != nil {
		region.Close()
		return nil, err
	}
	c, err := ChallengesIn(ctx, pkgcache.Over(db), h.Now)
	if err != nil {
		for _, a := range also {
			a.Close()
		}
		return nil, err
	}
	c.also = also
	return c, nil
}
