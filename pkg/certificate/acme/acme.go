// Package acme issues the certificates a cloud's own zone needs from an ACME
// CA, with golang.org/x/crypto/acme speaking the protocol.
//
// # HTTP-01, answered statelessly, and DNS-01 for the cloud's own zone
//
// A generated name resolves to every gateway node serving it, and a CA
// validating a challenge reaches whichever one its resolver picks — not
// necessarily the node that asked. An HTTP-01 answer is the token and the
// account key's thumbprint and nothing else, so a node holding the cloud's
// account key — or only its thumbprint, which is public — answers ANY node's
// challenge from the token in the URL. TLS-ALPN-01 carries no token in the
// handshake, so its answer is per-order state on one node, and is not used.
//
// What HTTP-01 cannot do is a wildcard. WithZone names one zone the Keeper
// presents for, and every name in that zone — the zone, a name under it, and
// `*.<zone>` — is then proved by DNS-01: the TXT value is presented before the
// challenge is accepted and withdrawn once it is decided. A wildcard covers
// one label, so `*.<zone>` covers the cloud's services (`<service>.<zone>`)
// and not the generated names, which are two labels under it and get their
// own certificates.
//
// # What is kept, and where
//
// A Store keeps each certificate and its key, so a restart reissues nothing:
// services/cm keeps them where the whole cloud reads them. A certificate
// is renewed once two thirds of its lifetime has gone, on a call that finds it
// so, while it keeps being served.
package acme

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	xacme "golang.org/x/crypto/acme"
	"golang.org/x/sync/singleflight"

	"github.com/taubyte/tau/pkg/certificate"
)

// ChallengePrefix is the path a CA fetches an HTTP-01 answer from.
const ChallengePrefix = "/.well-known/acme-challenge/"

// DefaultTimeout bounds one issuance, from the order to the certificate.
const DefaultTimeout = 2 * time.Minute

var (
	ErrDisabled     = errors.New("acme: issuance is not enabled")
	ErrNoAccountKey = errors.New("acme: no account key to sign as")
	ErrNoKeeper     = errors.New("acme: nowhere to keep what is issued")

	// ErrMiss is a Store holding nothing for a name.
	ErrMiss = errors.New("acme: nothing is kept for that name")
)

// Store keeps issued certificates: one PEM blob per name, the chain and the
// key together, as certificate.KeyPair reads it.
type Store interface {
	Load(ctx context.Context, name string) ([]byte, error)
	Keep(ctx context.Context, name string, blob []byte) error
}

// Presenter publishes DNS-01 answers: Present makes value one of the TXT
// records of `_acme-challenge.<fqdn>`, and CleanUp withdraws it.
type Presenter interface {
	Present(ctx context.Context, fqdn, value string) error
	CleanUp(ctx context.Context, fqdn, value string) error
}

// Keeper is what an issuer needs beside the CA: where its certificates are kept, and
// how a name in its zone is proved by DNS-01.
type Keeper interface {
	Store
	Presenter
}

// Issuer issues and keeps certificates for names.
type Issuer struct {
	client  *xacme.Client
	keeper  Keeper
	zone    string
	account *xacme.Account
	timeout time.Duration
	now     func() time.Time
	logf    func(string, ...any)

	regMu      sync.Mutex
	registered bool

	mu     sync.Mutex
	certs  map[string]*tls.Certificate
	flight singleflight.Group
}

// Option configures an Issuer.
type Option func(*Issuer)

// WithClock injects the clock renewal is decided by. Tests use it.
func WithClock(now func() time.Time) Option { return func(i *Issuer) { i.now = now } }

// WithTimeout bounds one issuance. Default DefaultTimeout.
func WithTimeout(d time.Duration) Option { return func(i *Issuer) { i.timeout = d } }

// WithLogger is where renewal failures, which no caller waits on, are said.
func WithLogger(logf func(string, ...any)) Option { return func(i *Issuer) { i.logf = logf } }

// WithZone proves every name in zone by DNS-01, presented through the Keeper.
func WithZone(zone string) Option {
	return func(i *Issuer) { i.zone = strings.ToLower(strings.Trim(zone, ".")) }
}

// New builds an issuer from an operator's config, signing as key and keeping what it
// issues through keeper. It reaches no CA: the account is registered on the first
// issuance.
func New(cfg certificate.ACME, key crypto.Signer, keeper Keeper, opts ...Option) (*Issuer, error) {
	if !cfg.Enabled {
		return nil, ErrDisabled
	}
	if key == nil {
		return nil, ErrNoAccountKey
	}
	if keeper == nil {
		return nil, ErrNoKeeper
	}

	httpClient, err := transport(cfg)
	if err != nil {
		return nil, err
	}
	account, err := accountOf(cfg)
	if err != nil {
		return nil, err
	}

	directory := cfg.Directory
	if directory == "" {
		directory = certificate.LetsEncrypt
	}
	i := &Issuer{
		client:  &xacme.Client{DirectoryURL: directory, HTTPClient: httpClient, Key: key},
		keeper:  keeper,
		account: account,
		timeout: DefaultTimeout,
		now:     time.Now,
		logf:    func(string, ...any) {},
		certs:   map[string]*tls.Certificate{},
	}
	for _, opt := range opts {
		opt(i)
	}

	return i, nil
}

// MintKey is a new account or leaf key, PEM.
func MintKey() (crypto.Signer, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

// ParseKey reads an account key, PEM (PKCS#1, PKCS#8 or SEC 1).
func ParseKey(data []byte) (crypto.Signer, error) { return parseKey(data) }

// Thumbprint is the account key's JWK thumbprint: what an HTTP-01 answer is
// the token and a dot in front of.
func (i *Issuer) Thumbprint() (string, error) { return Thumbprint(i.client.Key) }

// Thumbprint is key's JWK thumbprint.
func Thumbprint(key crypto.Signer) (string, error) { return xacme.JWKThumbprint(key.Public()) }

// Answer is the HTTP-01 answer for token under a thumbprint, for a node that
// holds only the thumbprint. False for a token no CA would send.
func Answer(thumbprint, token string) (string, bool) {
	if thumbprint == "" || !validToken(token) {
		return "", false
	}
	return token + "." + thumbprint, true
}

func validToken(token string) bool {
	return token != "" && strings.Trim(token, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// Check refuses a config New would refuse, without building anything: for a
// service that builds its issuer later, so a bad config fails at start.
func Check(cfg certificate.ACME) error {
	if !cfg.Enabled {
		return ErrDisabled
	}
	if _, err := transport(cfg); err != nil {
		return err
	}
	if _, err := accountOf(cfg); err != nil {
		return err
	}
	return nil
}

func accountOf(cfg certificate.ACME) (*xacme.Account, error) {
	a := &xacme.Account{}
	if cfg.Email != "" {
		a.Contact = []string{"mailto:" + cfg.Email}
	}
	switch {
	case cfg.EAB.KeyID == "" && cfg.EAB.HMAC == "":
	case cfg.EAB.KeyID == "" || cfg.EAB.HMAC == "":
		return nil, errors.New("acme: an external account binding needs both its key id and its hmac key")
	default:
		mac, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(cfg.EAB.HMAC, "="))
		if err != nil {
			return nil, fmt.Errorf("acme: the external account binding's hmac key is not base64url: %w", err)
		}
		a.ExternalAccountBinding = &xacme.ExternalAccountBinding{KID: cfg.EAB.KeyID, Key: mac}
	}
	return a, nil
}

// transport is how the directory is reached: the system's roots plus the
// operator's, or no verification when that was asked for.
func transport(cfg certificate.ACME) (*http.Client, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify}
	if cfg.RootCA != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(cfg.RootCA)) {
			return nil, errors.New("acme: the root CA holds no certificate")
		}
		t.TLSClientConfig.RootCAs = pool
	}
	return &http.Client{Transport: t, Timeout: time.Minute}, nil
}

func parseKey(data []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("acme: the account key is not PEM")
	}
	switch block.Type {
	case "RSA PRIVATE KEY":
		return x509.ParsePKCS1PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		return x509.ParseECPrivateKey(block.Bytes)
	case "PRIVATE KEY":
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}
		if s, ok := key.(crypto.Signer); ok {
			switch s.(type) {
			case *rsa.PrivateKey, *ecdsa.PrivateKey:
				return s, nil
			}
		}
		return nil, fmt.Errorf("acme: an account key of type %T cannot sign ACME requests", key)
	}
	return nil, fmt.Errorf("acme: unsupported account key type %q", block.Type)
}

// Challenge is the HTTP-01 answer for token, derived from the account key
// alone. False for a token no CA would send.
func (i *Issuer) Challenge(token string) (string, bool) {
	if !validToken(token) {
		return "", false
	}
	answer, err := i.client.HTTP01ChallengeResponse(token)
	return answer, err == nil
}

// Certificate is a certificate for name: the one kept, or one issued now.
func (i *Issuer) Certificate(ctx context.Context, name string) (tls.Certificate, error) {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if !hostname(name) {
		return tls.Certificate{}, fmt.Errorf("acme: %q is not a name a certificate can be issued for", name)
	}

	if cert := i.kept(ctx, name); cert != nil {
		if i.due(cert.Leaf) {
			// STILL VALID, so it keeps answering while its successor is
			// issued; a renewal that fails is retried on a later handshake.
			go func() {
				if _, err := i.issueOnce(name); err != nil {
					i.logf("acme: renewing %s: %v", name, err)
				}
			}()
		}
		return *cert, nil
	}

	res := i.flight.DoChan(name, func() (any, error) { return i.issue(name, []string{name}) })
	select {
	case <-ctx.Done():
		return tls.Certificate{}, fmt.Errorf("acme: issuing %s: %w", name, ctx.Err())
	case r := <-res:
		if r.Err != nil {
			return tls.Certificate{}, r.Err
		}
		return *r.Val.(*tls.Certificate), nil
	}
}

// Issue orders a certificate for name now, whatever is kept, and keeps it. A
// caller deciding renewal itself uses this rather than Certificate.
func (i *Issuer) Issue(name string) (*tls.Certificate, error) {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	return i.IssueFor(name, name)
}

// IssueFor orders one certificate for every one of names now, and keeps it under
// key: one order, each name's authorization proved, a leaf checked to name each.
// One order per key is placed at a time.
func (i *Issuer) IssueFor(key string, names ...string) (*tls.Certificate, error) {
	if len(names) == 0 {
		return nil, errors.New("acme: an order names nothing")
	}
	normal := make([]string, len(names))
	for n, name := range names {
		normal[n] = strings.ToLower(strings.TrimSuffix(name, "."))
		if !hostname(normal[n]) {
			return nil, fmt.Errorf("acme: %q is not a name a certificate can be issued for", name)
		}
	}
	v, err, _ := i.flight.Do(key, func() (any, error) { return i.issue(key, normal) })
	if err != nil {
		return nil, err
	}
	return v.(*tls.Certificate), nil
}

func (i *Issuer) issueOnce(name string) (*tls.Certificate, error) { return i.IssueFor(name, name) }

// hostname is a DNS name, or `*.` and one, which is also what makes it safe
// as a file name.
func hostname(name string) bool {
	name = strings.TrimPrefix(name, "*.")
	if name == "" || len(name) > 253 || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return false
	}
	return strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-.") == ""
}

// kept is the certificate in memory or in the store, unexpired, or nil.
func (i *Issuer) kept(ctx context.Context, name string) *tls.Certificate {
	i.mu.Lock()
	cert := i.certs[name]
	i.mu.Unlock()
	if cert == nil {
		data, err := i.keeper.Load(ctx, name)
		if err != nil {
			return nil
		}
		parsed, err := certificate.KeyPair(data)
		if err != nil {
			return nil
		}
		if parsed.Leaf == nil {
			if parsed.Leaf, err = x509.ParseCertificate(parsed.Certificate[0]); err != nil {
				return nil
			}
		}
		cert = &parsed
		i.remember(name, cert)
	}
	if !i.now().Before(cert.Leaf.NotAfter) {
		return nil
	}
	return cert
}

func (i *Issuer) remember(name string, cert *tls.Certificate) {
	i.mu.Lock()
	i.certs[name] = cert
	i.mu.Unlock()
}

// due is a certificate with less than a third of its lifetime left.
func (i *Issuer) due(leaf *x509.Certificate) bool {
	lifetime := leaf.NotAfter.Sub(leaf.NotBefore)
	return leaf.NotAfter.Sub(i.now()) < lifetime/3
}

func (i *Issuer) register(ctx context.Context) error {
	i.regMu.Lock()
	defer i.regMu.Unlock()
	if i.registered {
		return nil
	}
	if _, err := i.client.Register(ctx, i.account, xacme.AcceptTOS); err != nil && !errors.Is(err, xacme.ErrAccountAlreadyExists) {
		return fmt.Errorf("acme: registering the account: %w", err)
	}
	i.registered = true
	return nil
}

// issue orders, proves and fetches one certificate for names, and keeps it under
// kept.
func (i *Issuer) issue(kept string, names []string) (*tls.Certificate, error) {
	ctx, cancel := context.WithTimeout(context.Background(), i.timeout)
	defer cancel()

	what := strings.Join(names, ", ")
	if err := i.register(ctx); err != nil {
		return nil, err
	}
	order, err := i.client.AuthorizeOrder(ctx, xacme.DomainIDs(names...))
	if err != nil {
		return nil, fmt.Errorf("acme: ordering %s: %w", what, err)
	}
	for _, u := range order.AuthzURLs {
		if err := i.prove(ctx, u); err != nil {
			return nil, fmt.Errorf("acme: proving %s: %w", what, err)
		}
	}
	// The order as first returned keeps its finalize URL; a re-read of it
	// need not carry one.
	finalize := order.FinalizeURL
	if _, err := i.client.WaitOrder(ctx, order.URI); err != nil {
		return nil, fmt.Errorf("acme: %s: %w", what, err)
	}

	signer, _, err := MintKey()
	if err != nil {
		return nil, err
	}
	key := signer.(*ecdsa.PrivateKey)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: names}, key)
	if err != nil {
		return nil, err
	}
	chain, err := i.finalize(ctx, order.URI, finalize, csr)
	if err != nil {
		return nil, fmt.Errorf("acme: finalizing %s: %w", what, err)
	}
	leaf, err := x509.ParseCertificate(chain[0])
	if err != nil {
		return nil, fmt.Errorf("acme: %s: %w", what, err)
	}
	for _, name := range names {
		if err := leaf.VerifyHostname(strings.Replace(name, "*", "x", 1)); err != nil {
			return nil, fmt.Errorf("acme: the CA issued a certificate that does not name %s: %w", name, err)
		}
	}

	cert := &tls.Certificate{Certificate: chain, PrivateKey: key, Leaf: leaf}
	if err := i.keep(ctx, kept, chain, key); err != nil {
		return nil, err
	}
	i.remember(kept, cert)
	return cert, nil
}

// finalize submits the CSR and fetches the chain. A CA still processing answers
// with an order x/crypto polls by its Location header, which RFC 8555 does not
// require on a finalize (pebble omits it), so the order URL is polled instead.
func (i *Issuer) finalize(ctx context.Context, orderURL, finalizeURL string, csr []byte) ([][]byte, error) {
	chain, _, err := i.client.CreateOrderCert(ctx, finalizeURL, csr, true)
	if err == nil {
		return chain, nil
	}
	o, werr := i.client.WaitOrder(ctx, orderURL)
	if werr != nil || o.Status != xacme.StatusValid || o.CertURL == "" {
		return nil, err
	}
	return i.client.FetchCert(ctx, o.CertURL, true)
}

// byDNS is a name proved by DNS-01: one in the zone WithZone named.
func (i *Issuer) byDNS(name string) bool {
	if i.zone == "" {
		return false
	}
	bare := strings.TrimPrefix(name, "*.")
	return bare == i.zone || strings.HasSuffix(bare, "."+i.zone)
}

// prove settles one authorization of an order, by the challenge its name takes. A
// wildcard's identifier is its bare name, and its zone's wildcard is proved by
// DNS-01 as the zone is.
func (i *Issuer) prove(ctx context.Context, url string) error {
	z, err := i.client.GetAuthorization(ctx, url)
	if err != nil {
		return err
	}
	if z.Status == xacme.StatusValid {
		return nil
	}
	want := "http-01"
	if i.byDNS(z.Identifier.Value) {
		want = "dns-01"
	}
	for _, c := range z.Challenges {
		if c.Type != want {
			continue
		}
		if want == "dns-01" {
			return i.proveDNS(ctx, z, c)
		}
		return i.proveHTTP(ctx, z, c)
	}
	return fmt.Errorf("the CA offers no %s challenge", want)
}

// proveHTTP has the CA look: every gateway answers from the account key.
func (i *Issuer) proveHTTP(ctx context.Context, z *xacme.Authorization, c *xacme.Challenge) error {
	if _, err := i.client.Accept(ctx, c); err != nil {
		return err
	}
	_, err := i.client.WaitAuthorization(ctx, z.URI)
	return err
}

// proveDNS presents the TXT value, has the CA look, and withdraws it whatever
// the CA decided. The authorization's identifier is the bare name for a
// wildcard too, which is where RFC 8555 puts the record.
func (i *Issuer) proveDNS(ctx context.Context, z *xacme.Authorization, c *xacme.Challenge) error {
	value, err := i.client.DNS01ChallengeRecord(c.Token)
	if err != nil {
		return err
	}
	fqdn := z.Identifier.Value
	if err := i.keeper.Present(ctx, fqdn, value); err != nil {
		return fmt.Errorf("presenting the dns-01 record: %w", err)
	}
	defer func() {
		if err := i.keeper.CleanUp(context.WithoutCancel(ctx), fqdn, value); err != nil {
			i.logf("acme: withdrawing the dns-01 record of %s: %v", fqdn, err)
		}
	}()
	if _, err := i.client.Accept(ctx, c); err != nil {
		return err
	}
	_, err = i.client.WaitAuthorization(ctx, z.URI)
	return err
}

func (i *Issuer) keep(ctx context.Context, name string, chain [][]byte, key *ecdsa.PrivateKey) error {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	var out []byte
	for _, c := range chain {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c})...)
	}
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})...)
	return i.keeper.Keep(ctx, name, out)
}
