package acme

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mdns "github.com/miekg/dns"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
)

// The CA here is pebble, in process; nothing about ACME is faked. Its
// validation authority resolves every name to loopback and fetches the answer
// from a listener serving what the issuer holds open for the request's host and
// token, the way a gateway asks cm for it.

type cloud struct {
	directory string
	rootCA    string
	ca        *acmetest.CA
	// silent has the listener answer no HTTP-01 request.
	silent    atomic.Bool
	presented *presenter
}

// presenter is a zone's TXT records in memory, what the resolver answers
// DNS-01 lookups from, and the HTTP-01 answers held open, what the listener
// answers the CA from.
type presenter struct {
	mu      sync.Mutex
	records map[string][]string
	answers map[string]string
	held    []held
	fail    error
}

// held is one HTTP-01 answer as it was presented.
type held struct{ name, token, answer string }

func newPresenter() *presenter {
	return &presenter{records: map[string][]string{}, answers: map[string]string{}}
}

func (p *presenter) PresentHTTP(_ context.Context, name, token, answer string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	p.answers[name+"/"+token] = answer
	p.held = append(p.held, held{name, token, answer})
	return nil
}

func (p *presenter) CleanUpHTTP(_ context.Context, name, token string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.answers, name+"/"+token)
	return nil
}

func (p *presenter) answer(name, token string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	a, ok := p.answers[name+"/"+token]
	return a, ok
}

// open is how many HTTP-01 answers are held open now.
func (p *presenter) open() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.answers)
}

func (p *presenter) opened() []held {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.held)
}

func (p *presenter) Present(_ context.Context, fqdn, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail != nil {
		return p.fail
	}
	p.records[fqdn] = append(p.records[fqdn], value)
	return nil
}

func (p *presenter) CleanUp(_ context.Context, fqdn, value string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records[fqdn] = slices.DeleteFunc(p.records[fqdn], func(v string) bool { return v == value })
	return nil
}

func (p *presenter) lookup(fqdn string) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.records[fqdn])
}

func loopbackResolver(t *testing.T, txt *presenter) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &mdns.Server{Listener: l, Handler: mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		switch q.Qtype {
		case mdns.TypeA:
			m.Answer = []mdns.RR{&mdns.A{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET, Ttl: 1}, A: net.IPv4(127, 0, 0, 1)}}
		case mdns.TypeTXT:
			fqdn := strings.TrimSuffix(strings.TrimPrefix(q.Name, "_acme-challenge."), ".")
			for _, v := range txt.lookup(fqdn) {
				m.Answer = append(m.Answer, &mdns.TXT{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeTXT, Class: mdns.ClassINET, Ttl: 1}, Txt: []string{v}})
			}
		}
		w.WriteMsg(m)
	})}
	go srv.ActivateAndServe()
	t.Cleanup(func() { srv.Shutdown() })
	return l.Addr().String()
}

// newCloud starts pebble; eab, when set, is required of every account.
func newCloud(t *testing.T, eab map[string]string) *cloud {
	t.Helper()
	c := &cloud{presented: newPresenter(), ca: acmetest.Start(t, acmetest.Config{EAB: eab})}
	challenges := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.URL.Path, ChallengePrefix)
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		answer, ok := c.presented.answer(host, token)
		if !ok || c.silent.Load() {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, answer)
	}))
	t.Cleanup(challenges.Close)
	_, port, err := net.SplitHostPort(challenges.Listener.Addr().String())
	require.NoError(t, err)
	httpPort, err := strconv.Atoi(port)
	require.NoError(t, err)

	c.ca.Validate(httpPort, loopbackResolver(t, c.presented))
	cfg := c.ca.ACME()
	c.directory, c.rootCA = cfg.Directory, cfg.RootCA
	return c
}

func (c *cloud) issuer(t *testing.T, cfg certificate.ACME, k keeping, opts ...Option) *Issuer {
	t.Helper()
	return c.issuerAs(t, cfg, mint(t), k, opts...)
}

// issuerAs is an issuer signing as key.
func (c *cloud) issuerAs(t *testing.T, cfg certificate.ACME, key crypto.Signer, k keeping, opts ...Option) *Issuer {
	t.Helper()
	cfg.Enabled, cfg.Directory = true, c.directory
	if !cfg.InsecureSkipVerify {
		cfg.RootCA = c.rootCA
	}
	i, err := New(cfg, key, k, opts...)
	require.NoError(t, err)
	return i
}

// keeping is where an issuer under test keeps what it issues, and presents through
// the cloud's TXT records and HTTP-01 answers.
type keeping struct {
	*memStore
	*presenter
}

func (c *cloud) keeping() keeping {
	return keeping{memStore: &memStore{blobs: map[string][]byte{}}, presenter: c.presented}
}

// nowhere is a keeper with no CA behind it, for what never orders.
func nowhere() keeping {
	return keeping{memStore: &memStore{blobs: map[string][]byte{}}, presenter: newPresenter()}
}

func mint(t *testing.T) crypto.Signer {
	t.Helper()
	key, _, err := MintKey()
	require.NoError(t, err)
	return key
}

func (c *cloud) verify(t *testing.T, cert []byte, name string) {
	t.Helper()
	leaf, err := x509.ParseCertificate(cert)
	require.NoError(t, err)
	_, err = leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: c.ca.Roots(t), Intermediates: c.ca.Intermediates(t)})
	require.NoError(t, err)
}

func TestIssuesKeepsAndReloads(t *testing.T) {
	c := newCloud(t, nil)
	kept, key := c.keeping(), mint(t)
	i := c.issuerAs(t, certificate.ACME{Email: "ops@example.io"}, key, kept)

	cert, err := i.Certificate(t.Context(), "A.Shop.Example.IO.")
	require.NoError(t, err)
	c.verify(t, cert.Certificate[0], "a.shop.example.io")

	again, err := i.Certificate(t.Context(), "a.shop.example.io")
	require.NoError(t, err)
	require.Equal(t, cert.Certificate[0], again.Certificate[0], "a kept certificate is not reissued")

	// A NEW ISSUER OVER THE SAME STORE reloads it.
	reloaded := c.issuerAs(t, certificate.ACME{}, key, kept)
	got, err := reloaded.Certificate(t.Context(), "a.shop.example.io")
	require.NoError(t, err)
	require.Equal(t, cert.Certificate[0], got.Certificate[0])
}

func TestADueCertificateIsServedAndRenewed(t *testing.T) {
	c := newCloud(t, nil)
	now := time.Now()
	i := c.issuer(t, certificate.ACME{}, c.keeping(), WithClock(func() time.Time { return now }))
	first, err := i.Certificate(t.Context(), "r.example.io")
	require.NoError(t, err)

	// Two thirds of its life later it is still served, and replaced behind it.
	now = first.Leaf.NotBefore.Add(first.Leaf.NotAfter.Sub(first.Leaf.NotBefore) * 3 / 4)
	served, err := i.Certificate(t.Context(), "r.example.io")
	require.NoError(t, err)
	require.Equal(t, first.Certificate[0], served.Certificate[0])
	require.Eventually(t, func() bool {
		next, err := i.Certificate(t.Context(), "r.example.io")
		return err == nil && string(next.Certificate[0]) != string(first.Certificate[0])
	}, 30*time.Second, 50*time.Millisecond)

	// Past its end, a certificate is not served at all: it is reissued.
	now = now.Add(10 * 365 * 24 * time.Hour)
	require.Nil(t, i.kept(t.Context(), "r.example.io"))
}

func TestAnExternalAccountBindingIsPresented(t *testing.T) {
	mac := base64.RawURLEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	c := newCloud(t, map[string]string{"kid-1": mac})

	_, err := c.issuer(t, certificate.ACME{}, c.keeping()).Certificate(t.Context(), "e.example.io")
	require.ErrorContains(t, err, "registering the account", "the CA requires a binding")

	i := c.issuer(t, certificate.ACME{EAB: certificate.EAB{KeyID: "kid-1", HMAC: mac + "="}}, c.keeping())
	_, err = i.Certificate(t.Context(), "e.example.io")
	require.NoError(t, err)
}

func TestInsecureSkipVerifyReachesAnUntrustedDirectory(t *testing.T) {
	c := newCloud(t, nil)
	_, err := New(certificate.ACME{Enabled: true, Directory: c.directory}, mint(t), c.keeping())
	require.NoError(t, err)

	i := c.issuer(t, certificate.ACME{InsecureSkipVerify: true}, c.keeping())
	_, err = i.Certificate(t.Context(), "s.example.io")
	require.NoError(t, err)

	// Trusting neither, the directory is refused.
	cfg := certificate.ACME{Enabled: true, Directory: c.directory}
	untrusted, err := New(cfg, mint(t), c.keeping())
	require.NoError(t, err)
	_, err = untrusted.Certificate(t.Context(), "s.example.io")
	require.Error(t, err)
}

func TestAHandshakeGivesUpWithoutStoppingTheIssuance(t *testing.T) {
	c := newCloud(t, nil)
	i := c.issuer(t, certificate.ACME{}, c.keeping())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := i.Certificate(ctx, "c.example.io")
	require.ErrorIs(t, err, context.Canceled)
}

func TestWhatIsRefused(t *testing.T) {
	key := mint(t)
	_, err := New(certificate.ACME{}, key, nowhere())
	require.ErrorIs(t, err, ErrDisabled)
	require.ErrorIs(t, Check(certificate.ACME{}), ErrDisabled)
	require.NoError(t, Check(certificate.ACME{Enabled: true}))
	_, err = New(certificate.ACME{Enabled: true}, nil, nowhere())
	require.ErrorIs(t, err, ErrNoAccountKey)
	_, err = New(certificate.ACME{Enabled: true}, key, nil)
	require.ErrorIs(t, err, ErrNoKeeper)

	for name, cfg := range map[string]certificate.ACME{
		"half an eab":     {EAB: certificate.EAB{KeyID: "kid"}},
		"eab not base64":  {EAB: certificate.EAB{KeyID: "kid", HMAC: "*"}},
		"root ca nothing": {RootCA: "nope"},
	} {
		cfg.Enabled = true
		_, err := New(cfg, key, nowhere())
		require.Error(t, err, name)
		require.Error(t, Check(cfg), name)
	}
	for name, key := range map[string]string{
		"not pem":      "nope",
		"unknown type": string(pem.EncodeToMemory(&pem.Block{Type: "DSA PRIVATE KEY", Bytes: []byte{1}})),
		"ed25519":      pkcs8(t, ed25519Key(t)),
		"bad pkcs8":    string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte{1}})),
	} {
		_, err := ParseKey([]byte(key))
		require.Error(t, err, name)
	}

	i, err := New(certificate.ACME{Enabled: true}, key, nowhere())
	require.NoError(t, err)
	for _, name := range []string{"", ".x.io", "a..b", "a/b", strings.Repeat("a", 254)} {
		_, err := i.Certificate(t.Context(), name)
		require.ErrorContains(t, err, "not a name", name)
	}
}

func TestEveryAccountKeyFormParses(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	require.NoError(t, err)
	for name, key := range map[string]string{
		"pkcs1": string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)})),
		"sec1":  string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER})),
		"pkcs8": pkcs8(t, ecKey),
	} {
		_, err := ParseKey([]byte(key))
		require.NoError(t, err, name)
	}
}

func TestAKeptFileThatIsNotACertificateIsReissued(t *testing.T) {
	c := newCloud(t, nil)
	kept := c.keeping()
	i := c.issuer(t, certificate.ACME{}, kept)
	kept.blobs["k.example.io"] = []byte("garbage")
	cert, err := i.Certificate(t.Context(), "k.example.io")
	require.NoError(t, err)
	c.verify(t, cert.Certificate[0], "k.example.io")
}

func ed25519Key(t *testing.T) ed25519.PrivateKey {
	_, k, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	return k
}

func pkcs8(t *testing.T, key any) string {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestAChallengeTheCADoesNotSeeAnsweredFails(t *testing.T) {
	c := newCloud(t, nil)
	i := c.issuer(t, certificate.ACME{}, c.keeping())
	c.silent.Store(true)
	_, err := i.Certificate(t.Context(), "p.example.io")
	require.ErrorContains(t, err, "proving p.example.io")
	require.Zero(t, c.presented.open(), "an answer the CA failed is withdrawn too")
}

func TestAnIssuanceIsBounded(t *testing.T) {
	c := newCloud(t, nil)
	i := c.issuer(t, certificate.ACME{}, c.keeping(), WithTimeout(time.Nanosecond))
	_, err := i.Certificate(t.Context(), "t.example.io")
	require.Error(t, err)
}

func TestAFailedRenewalIsSaidAndTheOldCertificateKeepsServing(t *testing.T) {
	c := newCloud(t, nil)
	now := time.Now()
	said := make(chan string, 1)
	i := c.issuer(t, certificate.ACME{}, c.keeping(), WithClock(func() time.Time { return now }),
		WithLogger(func(format string, args ...any) { said <- format }))
	first, err := i.Certificate(t.Context(), "f.example.io")
	require.NoError(t, err)

	c.ca.Close()
	now = first.Leaf.NotAfter.Add(-time.Minute)
	served, err := i.Certificate(t.Context(), "f.example.io")
	require.NoError(t, err)
	require.Equal(t, first.Certificate[0], served.Certificate[0])
	select {
	case format := <-said:
		require.Contains(t, format, "renewing")
	case <-time.After(30 * time.Second):
		t.Fatal("a failed renewal was not said")
	}
}

func TestAStoreThatCannotKeepIsAnError(t *testing.T) {
	c := newCloud(t, nil)
	kept := c.keeping()
	kept.err = errors.New("the store is full")
	i := c.issuer(t, certificate.ACME{}, kept)
	_, err := i.Certificate(t.Context(), "w.example.io")
	require.ErrorContains(t, err, "the store is full")
}

// memStore is a Store in memory, as services/cm' is to the issuer, refusing to keep
// with err when it is set.
type memStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
	err   error
}

func (m *memStore) Load(_ context.Context, name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if b, ok := m.blobs[name]; ok {
		return b, nil
	}
	return nil, ErrMiss
}

func (m *memStore) Keep(_ context.Context, name string, blob []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.blobs[name] = blob
	return nil
}

func TestTheZoneItsNamesAndItsWildcardAreProvedByDNS01(t *testing.T) {
	c := newCloud(t, nil)
	store := c.keeping()
	i := c.issuer(t, certificate.ACME{}, store, WithZone("Tau.Example.IO."))
	// HTTP-01 answers nothing, so only DNS-01 can have proved these.
	c.silent.Store(true)

	for _, name := range []string{"*.tau.example.io", "build.tau.example.io", "tau.example.io"} {
		cert, err := i.Certificate(t.Context(), name)
		require.NoError(t, err, name)
		c.verify(t, cert.Certificate[0], strings.Replace(name, "*", "anything", 1))
		require.Contains(t, store.blobs, name, "kept in the store given")
	}
	require.Empty(t, c.presented.lookup("tau.example.io"), "every record is withdrawn once its challenge is decided")
	require.Empty(t, c.presented.opened(), "nothing in the zone is proved by HTTP-01")

	// A NAME OUTSIDE THE ZONE is still proved over HTTP-01.
	c.silent.Store(false)
	cert, err := i.Certificate(t.Context(), "shop.example.com")
	require.NoError(t, err)
	c.verify(t, cert.Certificate[0], "shop.example.com")
}

// One order covers names in and out of the zone, each proved its own way, and is
// kept under the key it was ordered for, never under a name.
func TestOneOrderNamesEveryNameItIsFor(t *testing.T) {
	c := newCloud(t, nil)
	store := c.keeping()
	i := c.issuer(t, certificate.ACME{}, store, WithZone("tau.example.io"))
	names := []string{"Shop.Example.com.", "*.tau.example.io", "api.example.com"}
	cert, err := i.IssueFor("held/project/certificate", names...)
	require.NoError(t, err)
	for _, name := range []string{"shop.example.com", "x.tau.example.io", "api.example.com"} {
		c.verify(t, cert.Certificate[0], name)
	}
	require.ElementsMatch(t, []string{"shop.example.com", "*.tau.example.io", "api.example.com"}, cert.Leaf.DNSNames)
	require.Contains(t, store.blobs, "held/project/certificate")
	require.NotContains(t, store.blobs, "shop.example.com")

	_, err = i.IssueFor("nothing")
	require.ErrorContains(t, err, "an order names nothing")
	_, err = i.IssueFor("bad", "shop.example.com", "not a name")
	require.ErrorContains(t, err, `"not a name" is not a name`)
}

func TestAPresenterThatFailsFailsTheIssuance(t *testing.T) {
	c := newCloud(t, nil)
	failing := newPresenter()
	failing.fail = errors.New("no cm node")
	i := c.issuer(t, certificate.ACME{}, keeping{memStore: &memStore{blobs: map[string][]byte{}}, presenter: failing}, WithZone("tau.example.io"))
	_, err := i.Certificate(t.Context(), "*.tau.example.io")
	require.ErrorContains(t, err, "presenting the dns-01 record")
	require.ErrorContains(t, err, "no cm node")
	_, err = i.Certificate(t.Context(), "shop.example.com")
	require.ErrorContains(t, err, "presenting the http-01 answer")
	require.ErrorContains(t, err, "no cm node")

	// AND A WILDCARD WITHOUT DNS-01 is refused by the CA's offer, by name.
	plain := c.issuer(t, certificate.ACME{}, c.keeping())
	_, err = plain.Certificate(t.Context(), "*.tau.example.io")
	require.ErrorContains(t, err, "no http-01 challenge")
}

// An HTTP-01 answer is held open for its name and token only while the CA looks:
// the key authorization of the account's key, withdrawn once the CA decided.
func TestAnHTTP01AnswerIsHeldOpenOnlyWhileItsChallengeIs(t *testing.T) {
	c := newCloud(t, nil)
	key := mint(t)
	i := c.issuerAs(t, certificate.ACME{}, key, c.keeping())
	_, err := i.Certificate(t.Context(), "Held.Example.IO.")
	require.NoError(t, err)
	thumb, err := Thumbprint(key)
	require.NoError(t, err)
	opened := c.presented.opened()
	require.Len(t, opened, 1)
	require.Equal(t, "held.example.io", opened[0].name)
	require.NotEmpty(t, opened[0].token)
	require.Equal(t, opened[0].token+"."+thumb, opened[0].answer)
	require.Zero(t, c.presented.open(), "withdrawn once the CA decided")
}

func TestIssueOrdersAgainWhateverIsKept(t *testing.T) {
	c := newCloud(t, nil)
	i := c.issuer(t, certificate.ACME{}, c.keeping())
	first, err := i.Certificate(t.Context(), "again.example.io")
	require.NoError(t, err)
	second, err := i.Issue("Again.Example.IO.")
	require.NoError(t, err)
	require.NotEqual(t, first.Leaf.SerialNumber, second.Leaf.SerialNumber)
	_, err = i.Issue("a/b")
	require.ErrorContains(t, err, "not a name")
}
