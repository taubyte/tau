package proxy

import (
	"crypto/tls"
	"fmt"
	"strings"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
)

// A proxy is the socket, so it terminates TLS itself, choosing per handshake by the
// name the client asks for. A name under the cloud's zone, its generated one, is
// answered with the operator's wildcard, via pkg/certificate, the same code that terminates a gateway's names. A
// name a zone injects is answered with the project certificate covering it, and a
// client naming none with the proxy's default; cm orders the one and keeps the
// other once it is uploaded, and a proxy holds neither yet, so those handshakes
// fail. A starttls proxy is refused: it would have to speak its protocol's opening.

// terminates says this proxy answers the TLS handshake itself.
func terminates(r specs.Resource) bool {
	return specs.ReadProxy(r).Tls.Mode == specs.ProxyTlsModeTerminate
}

// certificateFor is how this proxy answers a handshake, or an error naming why it
// cannot answer even its generated name.
func (s *Service) certificateFor(proj *specs.Project, hosts []string, r specs.Resource, id string) (*tls.Config, error) {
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
	fallback := specs.ReadProxy(r).Tls.DefaultName
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
			switch {
			case name == "":
				return nil, fmt.Errorf("%w: the handshake names no host, and its default certificate %s", ErrUnservable, notHeld(proj, fallback))
			case certificate.Under(s.cfg.CloudFqdn, name):
				return &wildcard, nil
			}
			if _, covering, ok := proj.CertificateFor(name); ok {
				return nil, fmt.Errorf("%w: %s is covered by certificate %s, which %s", ErrUnservable, name, covering, notHeld(proj, covering))
			}
			return nil, fmt.Errorf("%w: no certificate of the project covers %s", ErrUnservable, name)
		},
	}, nil
}

// notHeld says why a certificate is not one a proxy can present.
func notHeld(proj *specs.Project, id string) string {
	kind, scope, name, ok := proj.Locate(id)
	if !ok || kind != specs.KindCertificate {
		return "is not one this project holds"
	}
	r, _, err := proj.Resource(scope, kind, name)
	if err == nil && specs.ReadCertificate(r).Source == specs.CertificateSourceProvided {
		return "is uploaded to cm, and cm takes none yet"
	}
	return "is ordered by cm, and a proxy reaches no cm yet"
}

// wildcardFor is the cloud's own certificate, when it covers this name.
func (s *Service) wildcardFor(host string) (tls.Certificate, error) {
	cert, err := certificate.Wildcard(s.cfg.Wildcard, s.cfg.CloudFqdn, host)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: it terminates TLS on a generated name and %w", ErrUnservable, err)
	}
	return cert, nil
}
