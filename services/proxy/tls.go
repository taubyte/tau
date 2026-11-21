package proxy

import (
	"crypto/tls"
	"fmt"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
)

// A proxy is the socket, so it terminates TLS itself. One on a name under the cloud's
// zone answers with the operator's wildcard, via pkg/certificate, the same code that
// terminates a gateway's names. One in a zone of the project names a certificate
// resource, which cm orders or keeps once it is uploaded; a proxy holds neither yet,
// so it binds nothing.

// terminates says this proxy answers the TLS handshake itself.
func terminates(r specs.Resource) bool {
	return specs.ReadProxy(r).Tls.Mode == specs.ProxyTlsModeTerminate
}

// certificateFor is the certificate this proxy answers with, or an error
// naming what is missing.
func (s *Service) certificateFor(proj *specs.Project, r specs.Resource, host string) (*tls.Config, error) {
	if !terminates(r) {
		return nil, nil
	}
	if named := specs.ReadProxy(r).Certificate.Name; named != "" {
		return nil, fmt.Errorf("%w: it names certificate %s, which %s", ErrUnservable, named, notHeld(proj, named))
	}
	cert, err := s.wildcardFor(host)
	if err != nil {
		return nil, err
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}, nil
}

// notHeld says why a named certificate is not one a proxy can present.
func notHeld(proj *specs.Project, id string) string {
	kind, scope, name, ok := proj.Locate(id)
	if !ok || kind != specs.KindCertificate {
		return "this project does not hold"
	}
	r, _, err := proj.Resource(scope, kind, name)
	if err == nil && specs.ReadCertificate(r).Source == specs.CertificateSourceProvided {
		return "is uploaded to cm, and cm takes none yet"
	}
	return "cm orders, and a proxy reaches no cm yet"
}

// wildcardFor is the cloud's own certificate, when it covers this name.
func (s *Service) wildcardFor(host string) (tls.Certificate, error) {
	cert, err := certificate.Wildcard(s.cfg.Wildcard, s.cfg.CloudFqdn, host)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: it terminates TLS on a generated name and %w", ErrUnservable, err)
	}
	return cert, nil
}
