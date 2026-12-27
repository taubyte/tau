package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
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
//	generated   the one cm serves the name with: its own, or its deployment's
//	            wildcard where the cloud answers with wildcards (services/cm)
//	acme        the one cm orders for exactly the names the certificate declares,
//	            once their zones are proven the project's (services/cm)
//	provided    the newest one uploaded through control to cm, while it covers
//	            every name the certificate declares
//
// A generated name in a cloud that orders no certificate fails its handshake only;
// it is still served over plain HTTP. A provided certificate on a node that
// terminates nothing is refused over plain HTTP: serving it in the clear would skip
// a control the author asked for.

// acmeChallengePrefix is where a CA fetches an HTTP-01 answer.
const acmeChallengePrefix = "/.well-known/acme-challenge/"

// answerChallenge answers a CA's HTTP-01 request with what cm holds open for its
// host and token: 404 when cm says none is, and 503 when no cm node could say,
// which is not a no.
func (s *Service) answerChallenge(w http.ResponseWriter, r *http.Request, token string) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Timeout)
	defer cancel()
	host := hostOf(r)
	answer, err := s.issuer.Challenge(ctx, host, token)
	switch {
	case errors.Is(err, cm.ErrNoAnswer):
		http.NotFound(w, r)
		return
	case err != nil:
		s.logger.Warnf("no cm node answered the HTTP-01 challenge of %s: %v", host, err)
		http.Error(w, "cm cannot be asked for that answer now", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, answer)
}

var (
	// ErrNoServerName is a handshake that named nothing: without SNI there is
	// no gateway to ask, and guessing one would answer with somebody else's.
	ErrNoServerName = errors.New("gateway: the handshake names no server, so no gateway's certificate can answer it")

	// ErrNoCertificate is a gateway whose certificate this node cannot produce.
	ErrNoCertificate = errors.New("gateway: this node holds no certificate for that name")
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

	cert, err := s.certificateOf(ctx, proj, projectName, name)
	if err != nil {
		s.logger.Warnf("%s/%s: no certificate answers %s: %v", projectName, environment, name, err)
		return nil, err
	}
	return &cert, nil
}

// certificateOf is the certificate one name is answered with, from cm: under the
// cloud's own zone the one cm serves the generated name with, else the project's
// certificate covering it.
func (s *Service) certificateOf(ctx context.Context, proj *specs.Project, projectName, name string) (tls.Certificate, error) {
	if certificate.Under(s.cfg.CloudFqdn, name) {
		if s.issuer == nil || !s.issuer.Ordering() {
			return tls.Certificate{}, fmt.Errorf("%w: %s is generated, and this cloud orders no certificate", ErrNoCertificate, name)
		}
		cert, err := s.issuer.Certificate(ctx, name)
		if err != nil {
			return tls.Certificate{}, fmt.Errorf("%w: %w", ErrNoCertificate, err)
		}
		return cert, nil
	}
	_, id, ok := proj.CertificateFor(name)
	if !ok {
		return tls.Certificate{}, fmt.Errorf("%w: no certificate of the project covers %s", ErrNoCertificate, name)
	}
	issuer, ok := s.issuer.(ProjectIssuer)
	if !ok {
		return tls.Certificate{}, fmt.Errorf("%w: %s is covered by certificate %s, and this node reaches no cm to hold it", ErrNoCertificate, name, id)
	}
	declared, err := cm.DeclaredOf(projectName, proj, id)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: %w", ErrNoCertificate, err)
	}
	cert, err := issuer.ForCertificate(ctx, declared)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%w: certificate %s: %w", ErrNoCertificate, id, err)
	}
	return cert, nil
}

// cleartext is why a request over plain HTTP is refused, or "" when it is not: a
// name served with a provided certificate, reached on a node that terminates
// nothing.
func (s *Service) cleartext(proj *specs.Project, r *http.Request, name string) string {
	if r.TLS != nil || s.cfg.TLS || certificate.Under(s.cfg.CloudFqdn, name) {
		return ""
	}
	if cert, _, ok := proj.CertificateFor(name); !ok || cert.Source != specs.CertificateSourceProvided {
		return ""
	}
	return "this name provides its own certificate, and this node serves no TLS to present it with"
}
