package proxy

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"time"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
)

// A proxy is the socket, so it terminates TLS itself, choosing per handshake by the
// name the client asks for. A name under the cloud's zone, its generated one, is
// answered with the operator's wildcard, via pkg/certificate, the same code that
// terminates a gateway's names. A name a zone injects is answered with the project
// certificate covering it, and a client naming none with the proxy's default: cm
// orders the one or keeps it uploaded, and hands it over per handshake. A starttls
// proxy is refused: it would have to speak its protocol's opening.

// certificateTimeout is how long a handshake waits on cm for its certificate: a
// first order is placed while it waits.
const certificateTimeout = 30 * time.Second

// terminates says this proxy answers the TLS handshake itself.
func terminates(r specs.Resource) bool {
	return specs.ReadProxy(r).Tls.Mode == specs.ProxyTlsModeTerminate
}

// certificateFor is how a proxy of project answers a handshake, or an error naming
// why it cannot answer even its generated name.
func (s *Service) certificateFor(project string, proj *specs.Project, hosts []string, r specs.Resource, id string) (*tls.Config, error) {
	if specs.ReadProxy(r).Tls.Mode == specs.ProxyTlsModeStarttls {
		return nil, fmt.Errorf("%w: it upgrades to TLS with STARTTLS, and a proxy speaks no protocol's opening yet", ErrUnservable)
	}
	if !terminates(r) {
		return nil, nil
	}
	wildcard, err := s.wildcardFor(s.generatedOf(proj, hosts, id))
	if err != nil {
		return nil, err
	}
	fallback := specs.ReadProxy(r).Tls.Default
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
			switch {
			case name == "":
				return s.held(hello, project, proj, fallback)
			case certificate.Under(s.cfg.CloudFqdn, name):
				return &wildcard, nil
			}
			_, covering, ok := proj.CertificateFor(name)
			if !ok {
				return nil, fmt.Errorf("%w: no certificate of the project covers %s", ErrUnservable, name)
			}
			return s.held(hello, project, proj, covering)
		},
	}, nil
}

// held is the project's certificate id as cm serves it.
func (s *Service) held(hello *tls.ClientHelloInfo, project string, proj *specs.Project, id string) (*tls.Certificate, error) {
	if s.reach.certs == nil {
		return nil, fmt.Errorf("%w: certificate %s is held by cm, and this node reaches no cm to ask", ErrUnservable, id)
	}
	declared, err := cm.DeclaredOf(project, proj, id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnservable, err)
	}
	ctx := hello.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, certificateTimeout)
	defer cancel()
	cert, err := s.reach.certs.ForCertificate(ctx, declared)
	if err != nil {
		return nil, fmt.Errorf("%w: certificate %s: %w", ErrUnservable, id, err)
	}
	return &cert, nil
}

// wildcardFor is the cloud's own certificate, when it covers this name.
func (s *Service) wildcardFor(host string) (tls.Certificate, error) {
	cert, err := certificate.Wildcard(s.cfg.Wildcard, s.cfg.CloudFqdn, host)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: it terminates TLS on a generated name and %w", ErrUnservable, err)
	}
	return cert, nil
}
