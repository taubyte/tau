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
// name the client asks for, every certificate from cm, as a gateway's are. Its
// generated name is answered with the one cm serves the name with: its own, or its
// deployment's wildcard where the cloud answers with wildcards. A name a zone
// injects is answered with the project certificate covering it, and a client naming
// none with the proxy's default: cm orders the one or keeps it uploaded. A name cm
// cannot answer fails its handshake only. A starttls proxy answers the same
// handshake once its client asks for it (starttls.go).

// certificateTimeout is how long a handshake waits on cm for its certificate: a
// first order is placed while it waits.
const certificateTimeout = 30 * time.Second

// answersTLS says this proxy answers the TLS handshake itself: from the first byte,
// or once its client asks.
func answersTLS(r specs.Resource) bool {
	mode := specs.ReadProxy(r).Tls.Mode
	return mode == specs.ProxyTlsModeTerminate || mode == specs.ProxyTlsModeStarttls
}

// certificateFor is how a proxy of project answers a handshake, nil for one that
// answers none.
func (s *Service) certificateFor(project string, proj *specs.Project, hosts []string, r specs.Resource, id string) *tls.Config {
	if !answersTLS(r) {
		return nil
	}
	generated := s.generatedOf(proj, hosts, id)
	fallback := specs.ReadProxy(r).Tls.Default
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
			cert, err := s.answering(hello, project, proj, name, generated, fallback)
			if err != nil {
				s.warn("proxy: %s of %s answers no handshake for %q: %v", id, project, name, err)
			}
			return cert, err
		},
	}
}

// answering is the certificate a handshake asking for name is answered with.
func (s *Service) answering(hello *tls.ClientHelloInfo, project string, proj *specs.Project, name, generated, fallback string) (*tls.Certificate, error) {
	switch {
	case name == "":
		return s.held(hello, project, proj, fallback)
	case name == generated:
		return s.issued(hello, name)
	case certificate.Under(s.cfg.CloudFqdn, name):
		// A NAME THE CLOUD DID NOT GIVE THIS PROXY is asked of no one: a client naming
		// one at random would have cm order it.
		return nil, fmt.Errorf("%w: %s is in the cloud's zone, and the name the cloud gave this proxy is %q", ErrUnservable, name, generated)
	}
	_, covering, ok := proj.CertificateFor(name)
	if !ok {
		return nil, fmt.Errorf("%w: no certificate of the project covers %s", ErrUnservable, name)
	}
	return s.held(hello, project, proj, covering)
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
	ctx, cancel := waiting(hello)
	defer cancel()
	cert, err := s.reach.certs.ForCertificate(ctx, declared)
	if err != nil {
		return nil, fmt.Errorf("%w: certificate %s: %w", ErrUnservable, id, err)
	}
	return &cert, nil
}

// issued is the certificate cm serves the proxy's generated name with.
func (s *Service) issued(hello *tls.ClientHelloInfo, name string) (*tls.Certificate, error) {
	if s.reach.certs == nil {
		return nil, fmt.Errorf("%w: %s is the cloud's name for it, and this node reaches no cm to ask", ErrUnservable, name)
	}
	ctx, cancel := waiting(hello)
	defer cancel()
	cert, err := s.reach.certs.Certificate(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrUnservable, name, err)
	}
	return &cert, nil
}

// waiting is how long the handshake waits on cm.
func waiting(hello *tls.ClientHelloInfo) (context.Context, context.CancelFunc) {
	ctx := hello.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, certificateTimeout)
}
