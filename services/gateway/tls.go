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
	"github.com/taubyte/tau/services/manifests"
)

// Handler is served by a composer; Certificate is its tls.Config GetCertificate,
// asked per handshake by server name, because only the gateway can read which
// certificate the gateway answering that name declares. instance/boot binds it.
//
// A name in a zone of the project is served with the certificate resource its
// gateway names; a name under the cloud's own zone names none:
//
//	none        the operator's wildcard for the cloud's zone when it covers the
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

	candidates := s.candidatesAt(proj, name, projectName)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: nothing serves %s in this environment", ErrNoCertificate, name)
	}

	cert, err := s.certificateOf(ctx, proj, sourceOf(proj, candidates), projectName, name)
	if err != nil {
		s.logger.Warnf("%s/%s: no certificate answers %s: %v", projectName, environment, name, err)
		return nil, err
	}
	return &cert, nil
}

// sourceOf is the source of the certificate that answers a name, "" when none is
// named. One name may have several gateways, one per path, and one handshake: the
// first naming a provided certificate answers, otherwise the first naming one.
func sourceOf(proj *specs.Project, candidates []candidate) string {
	var source string
	for _, c := range candidates {
		switch named := certificateNamed(proj, c.gateway); named {
		case specs.CertificateSourceProvided:
			return named
		case "":
		default:
			if source == "" {
				source = named
			}
		}
	}
	return source
}

// certificateNamed is the source of the certificate resource a gateway names, ""
// when it names none this project holds.
func certificateNamed(proj *specs.Project, gw specs.Gateway) string {
	if proj == nil || gw.Certificate.Name == "" {
		return ""
	}
	kind, scope, name, ok := proj.Locate(gw.Certificate.Name)
	if !ok || kind != specs.KindCertificate {
		return ""
	}
	r, _, err := proj.Resource(scope, kind, name)
	if err != nil {
		return ""
	}
	return specs.ReadCertificate(r).Source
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

// cleartext is why a request over plain HTTP is refused, or "" when it is not:
// a gateway providing its own certificate, reached on a node that terminates
// nothing.
func (s *Service) cleartext(proj *specs.Project, m match, r *http.Request) string {
	if r.TLS != nil || s.cfg.TLS {
		return ""
	}
	if certificateNamed(proj, m.gateway) != specs.CertificateSourceProvided {
		return ""
	}
	return "this name provides its own certificate, and this node serves no TLS to present it with"
}
