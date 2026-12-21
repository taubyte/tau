package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
)

// Handler is served by a composer; Certificate is its tls.Config GetCertificate,
// asked per handshake by server name, because only the gateway can read which
// project answers that name. instance/boot binds it.
//
// A name a zone injects is served with the project's certificate covering it most
// exactly; nothing names one. A generated name, under the cloud's own zone, is
// covered by none of the project's:
//
//	generated   the operator's wildcard for the cloud's zone when it covers the
//	            name (pkg/certificate's Wildcard); otherwise, under the zone,
//	            one issued by ACME when the node has an Issuer
//	acme        one issued by ACME for the name, once its zone is proven the
//	            project's (services/cm)
//	provided    uploaded through control to cm, which takes none yet, so the
//	            handshake fails
//
// A name the wildcard does not cover fails its handshake only; it is still served
// over plain HTTP. A provided certificate on a node that terminates nothing is
// refused over plain HTTP: serving it in the clear would skip a control the author
// asked for.

// acmeChallengePrefix is where a CA fetches an HTTP-01 answer.
const acmeChallengePrefix = "/.well-known/acme-challenge/"

var (
	// ErrNoServerName is a handshake that named nothing: without SNI there is
	// no gateway to ask, and guessing one would answer with somebody else's.
	ErrNoServerName = errors.New("gateway: the handshake names no server, so no gateway's certificate can answer it")

	// ErrNoCertificate is a gateway whose certificate this node cannot produce.
	ErrNoCertificate = errors.New("gateway: this node holds no certificate for that name")

	// ErrProvidedNotServed is a provided certificate: cm keeps one once it is uploaded
	// through control, which is not built, so nothing holds it to present.
	ErrProvidedNotServed = errors.New("gateway: a provided certificate is uploaded to cm, which takes none yet")
)

// Certificate answers one handshake: the certificate the gateway serving its
// server name declares. It is a tls.Config's GetCertificate.
func (s *Service) Certificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	if name == "" {
		return nil, ErrNoServerName
	}

	ctx := hello.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	projectName, environment, err := s.hosts.ResolveHost(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoCertificate, name, err)
	}
	proj, _, err := s.projects.At(ctx, manifests.Deployment{Project: projectName, Environment: environment})
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoCertificate, name, err)
	}

	if _, ok := s.gatewayAt(proj, name); !ok {
		return nil, fmt.Errorf("%w: nothing serves %s in this environment", ErrNoCertificate, name)
	}

	source, err := s.sourceOf(proj, name)
	if err != nil {
		return nil, err
	}
	cert, err := s.certificateOf(ctx, proj, source, projectName, name)
	if err != nil {
		s.logger.Warnf("%s/%s: no certificate answers %s: %v", projectName, environment, name, err)
		return nil, err
	}
	return &cert, nil
}

// sourceOf is the source of the certificate a name is served with: "" for a name
// under the cloud's own zone, which the cloud covers, else that of the project's
// certificate covering it.
func (s *Service) sourceOf(proj *specs.Project, name string) (string, error) {
	if certificate.Under(s.cfg.CloudFqdn, name) {
		return "", nil
	}
	cert, _, ok := proj.CertificateFor(name)
	if !ok {
		return "", fmt.Errorf("%w: no certificate of the project covers %s", ErrNoCertificate, name)
	}
	return cert.Source, nil
}

// certificateOf is the certificate a source answers one name with.
func (s *Service) certificateOf(ctx context.Context, proj *specs.Project, source, projectName, name string) (tls.Certificate, error) {
	switch source {
	case specs.CertificateSourceProvided:
		return tls.Certificate{}, ErrProvidedNotServed

	case specs.CertificateSourceAcme, "":
		// A name in the project's own zone is ordered only once the zone is proven the
		// project's; the issuer checks.
		if p, ok := s.issuer.(ProjectIssuer); ok && !certificate.Under(s.cfg.CloudFqdn, name) {
			if zone := zoneOf(proj, name); zone != "" {
				cert, err := p.ForProject(ctx, projectName, zone, name)
				if err != nil {
					return tls.Certificate{}, fmt.Errorf("%w: %w", ErrNoCertificate, err)
				}
				return cert, nil
			}
		}
		cert, err := certificate.Wildcard(s.cfg.Wildcard, s.cfg.CloudFqdn, name)
		// The operator's wildcard first, when it covers the name. Otherwise only a name
		// under the cloud's zone is issued.
		if errors.Is(err, certificate.ErrNoWildcard) && s.issuer != nil && certificate.Under(s.cfg.CloudFqdn, name) {
			cert, err = s.issuer.Certificate(ctx, name)
		}
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("%w: %w", ErrNoCertificate, err)
		}
		return cert, nil
	}
	return tls.Certificate{}, fmt.Errorf("%w: its certificate source is %q", ErrNoCertificate, source)
}

// zoneOf is the project's zone name is in, the deepest when zones nest.
func zoneOf(p *specs.Project, name string) string {
	var best string
	for _, z := range p.Zones() {
		fqdn := strings.ToLower(strings.TrimSuffix(z.Fqdn, "."))
		if (name == fqdn || strings.HasSuffix(name, "."+fqdn)) && len(fqdn) > len(best) {
			best = fqdn
		}
	}
	return best
}

// cleartext is why a request over plain HTTP is refused, or "" when it is not: a
// name served with a provided certificate, reached on a node that terminates
// nothing.
func (s *Service) cleartext(proj *specs.Project, r *http.Request, name string) string {
	if r.TLS != nil || s.cfg.TLS {
		return ""
	}
	if source, err := s.sourceOf(proj, name); err != nil || source != specs.CertificateSourceProvided {
		return ""
	}
	return "this name provides its own certificate, and this node serves no TLS to present it with"
}
