package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	"github.com/taubyte/tau/pkg/specs"
)

// A project's certificate is a resource it declares: cm keeps its issuances under
// the project and the certificate's id, whichever names they cover, and serves one
// for the names a deployment declares. An ordered one is ordered for exactly those
// names; an uploaded one is served while it covers every one of them.

var (
	// ErrBadCertificate is a project's certificate named without its project or its
	// id, or with a name outside the zone given for it.
	ErrBadCertificate = errors.New("cm: a project's certificate is its project id, its id, and names each in its zone")

	// ErrUnfit is a certificate cm refuses to keep: one whose leaf misses a name it
	// must cover, whose key is not the leaf's, or that is not valid now.
	ErrUnfit = errors.New("cm: the certificate does not fit")

	// ErrUndeclared is a certificate id the project's deployment declares nothing as.
	ErrUndeclared = errors.New("cm: the project declares no such certificate")
)

// Declared is a project's certificate as a deployment declares it: what cm is asked
// for.
type Declared struct {
	Project, ID string
	// Provided is uploaded through control rather than ordered.
	Provided bool
	// Names are what it covers, sorted, each with the zone of the project's it is in.
	Names []DeclaredName
}

// DeclaredName is one name a certificate declares, and the zone it is in.
type DeclaredName struct{ Name, Zone string }

// DeclaredOf is certificate id of proj, a deployment of project, as cm is asked for
// it: each name with the deepest of the project's zones it is in, "" for none.
func DeclaredOf(project string, proj *specs.Project, id string) (Declared, error) {
	kind, scope, name, ok := proj.Locate(id)
	if !ok || kind != specs.KindCertificate {
		return Declared{}, fmt.Errorf("%w: %s", ErrUndeclared, id)
	}
	r, _, err := proj.Resource(scope, kind, name)
	if err != nil {
		return Declared{}, fmt.Errorf("%w: %s: %w", ErrUndeclared, id, err)
	}
	c := specs.ReadCertificate(r)
	zones := append(proj.Zones(), proj.ExternalZones()...)
	d := Declared{Project: project, ID: id, Provided: c.Source == specs.CertificateSourceProvided}
	for _, n := range c.Names {
		n = Normal(n)
		d.Names = append(d.Names, DeclaredName{Name: n, Zone: zoneOf(zones, strings.TrimPrefix(n, "*."))})
	}
	slices.SortFunc(d.Names, func(a, b DeclaredName) int { return strings.Compare(a.Name, b.Name) })
	d.Names = slices.Compact(d.Names)
	return d, nil
}

// zoneOf is the deepest of zones name is in.
func zoneOf(zones []specs.Zone, name string) string {
	var best string
	for _, z := range zones {
		if Under(z.Fqdn, name) && len(z.Fqdn) > len(best) {
			best = z.Fqdn
		}
	}
	return best
}

// Ref is the certificate as cm names it.
func (d Declared) Ref() *cmv1.CertificateRef {
	return &cmv1.CertificateRef{Project: d.Project, Id: d.ID}
}

// Bare is its names alone.
func (d Declared) Bare() []string {
	out := make([]string, len(d.Names))
	for i, n := range d.Names {
		out[i] = n.Name
	}
	return out
}

// Request is what cm is asked for d with.
func (d Declared) Request() *cmv1.ObtainRequest {
	req := &cmv1.ObtainRequest{Certificate: d.Ref(), Provided: d.Provided}
	for _, n := range d.Names {
		req.Names = append(req.Names, &cmv1.DeclaredName{Name: n.Name, Zone: n.Zone})
	}
	return req
}

// Uncovered is every one of names leaf does not cover: a name, by a leaf naming it
// or the wildcard one label above it; a wildcard, only by a leaf naming that wildcard.
func Uncovered(leaf *x509.Certificate, names []string) []string {
	var out []string
	for _, n := range names {
		n = Normal(n)
		covered := leaf.VerifyHostname(n) == nil
		if strings.HasPrefix(n, "*.") {
			covered = slices.ContainsFunc(leaf.DNSNames, func(san string) bool { return Normal(san) == n })
		}
		if !covered {
			out = append(out, n)
		}
	}
	return out
}

// Fit is a provided certificate checked as cm keeps one: its key the leaf's, its
// leaf valid at now and covering every one of names. It answers the chain's
// certificates alone, PEM, so a key pasted into the chain's file stays out of what
// is kept public, and the leaf.
func Fit(chain, key []byte, names []string, now time.Time) ([]byte, *x509.Certificate, error) {
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: its chain and key are not a PEM chain and the private key of its leaf: %w", ErrUnfit, err)
	}
	leaf := pair.Leaf
	if leaf == nil {
		if leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, nil, fmt.Errorf("%w: %w", ErrUnfit, err)
		}
	}
	switch {
	case now.Before(leaf.NotBefore):
		return nil, nil, fmt.Errorf("%w: it is not valid until %s", ErrUnfit, leaf.NotBefore.UTC().Format(time.RFC3339))
	case !now.Before(leaf.NotAfter):
		return nil, nil, fmt.Errorf("%w: it expired at %s", ErrUnfit, leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if missing := Uncovered(leaf, names); len(missing) > 0 {
		return nil, nil, fmt.Errorf("%w: it does not cover %s", ErrUnfit, strings.Join(missing, ", "))
	}
	var out []byte
	for _, der := range pair.Certificate {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	return out, leaf, nil
}

// ForCertificate is the certificate cm serves d with, and its key.
func (c *Certificates) ForCertificate(ctx context.Context, d Declared) (tls.Certificate, error) {
	return c.certificate(ctx, certRead{project: d.Project, id: d.ID, provided: d.Provided, names: encodeNames(d.Names)})
}

// encodeNames is names as one comparable value, a cache key's: "name zone" lines.
func encodeNames(names []DeclaredName) string {
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(n.Name)
		b.WriteByte(' ')
		b.WriteString(n.Zone)
	}
	return b.String()
}

func decodeNames(s string) []DeclaredName {
	if s == "" {
		return nil
	}
	var out []DeclaredName
	for line := range strings.SplitSeq(s, "\n") {
		name, zone, _ := strings.Cut(line, " ")
		out = append(out, DeclaredName{Name: name, Zone: zone})
	}
	return out
}

var uploading = refusals{invalid: ErrUnfit, missing: ErrUndeclared}

// Held is the newest certificate cm keeps for a project's certificate, uploaded
// when provided and ordered otherwise, its chain only; ErrNotKept when it keeps none.
func (k *Kept) Held(ctx context.Context, ref *cmv1.CertificateRef, provided bool) (*cmv1.Issued, error) {
	return read(ctx, k.conns, &cmv1.CertificateRequest{Certificate: ref, Provided: provided}, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Certificate, keeping)
}

// Upload keeps a project's provided certificate, refused with ErrUnfit unless it
// covers every one of names, its key is the leaf's, and it is valid now.
func (k *Kept) Upload(ctx context.Context, ref *cmv1.CertificateRef, chain, key []byte, names []string) (*cmv1.Issued, error) {
	return ask(ctx, k.conns, &cmv1.UploadRequest{Certificate: ref, Chain: chain, Key: key, Names: names}, cmv1connect.NewCertificateServiceClient, cmv1connect.CertificateServiceClient.Upload, uploading, once{})
}
