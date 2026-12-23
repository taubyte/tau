// Package acmetest runs pebble, Let's Encrypt's test CA, in process, for tests that
// issue real certificates.
package acmetest

import (
	"crypto/x509"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/certificate"
)

// CA serves an ACME directory over TLS. Its validation authority is built by
// Validate, since it must be told where the names it proves are answered, which a
// test often learns only once its cloud is up; until then the directory answers 503.
type CA struct {
	server    *httptest.Server
	authority *ca.CAImpl
	store     *db.MemoryStore
	logger    *log.Logger
	eab       bool
	front     atomic.Pointer[http.Handler]
}

// Config is what a test asks of its CA.
type Config struct {
	// EAB is the external account bindings an account must present, key id to the
	// base64url HMAC key; empty requires none.
	EAB map[string]string
}

// Start starts a CA, closed when t ends.
func Start(t testing.TB, cfg Config) *CA {
	t.Helper()
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	// NO NONCE IS REJECTED: pebble refuses 5% of good nonces by default, and each
	// refusal costs the client an exponential backoff of up to ten seconds, so a run
	// that drew a few spent its whole wait on them. Retrying a bad nonce is the ACME
	// client's job, not what a test is about.
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	// EVERY ORDER IS PROVED: pebble otherwise reuses a valid authorization half the
	// time. At 0 it still does one time in a hundred, so no test may rely on a second
	// order being proved.
	t.Setenv("PEBBLE_AUTHZREUSE", "0")
	c := &CA{store: db.NewMemoryStore(), logger: log.New(io.Discard, "", 0), eab: len(cfg.EAB) > 0}
	for kid, key := range cfg.EAB {
		require.NoError(t, c.store.AddExternalAccountKeyByID(kid, key))
	}
	c.authority = ca.New(c.logger, c.store, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})
	c.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := c.front.Load()
		if h == nil {
			http.Error(w, "not yet", http.StatusServiceUnavailable)
			return
		}
		(*h).ServeHTTP(w, r)
	}))
	t.Cleanup(c.server.Close)
	return c
}

// Validate has the CA prove a name by fetching HTTP-01 from httpPort on the address
// the resolver gives it, and DNS-01 from the resolver itself, a host:port asked over
// TCP. A test proving by DNS-01 only gives a port nothing serves.
func (c *CA) Validate(httpPort int, resolver string) {
	v := va.New(c.logger, httpPort, 0, false, resolver, c.store)
	front := wfe.New(c.logger, c.store, v, c.authority, nil, false, c.eab, 0, 0)
	h := front.Handler()
	c.front.Store(&h)
}

// ACME is how a node orders from this CA.
func (c *CA) ACME() certificate.ACME {
	return certificate.ACME{
		Enabled:   true,
		Directory: c.server.URL + "/dir",
		RootCA:    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.server.Certificate().Raw})),
	}
}

// Roots is the pool a client verifies what the CA issued with.
func (c *CA) Roots(t testing.TB) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(c.authority.GetRootCert(0).PEM()))
	return pool
}

// Intermediates is the pool of the certificate the CA signs a leaf with.
func (c *CA) Intermediates(t testing.TB) *x509.CertPool {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(c.authority.GetIntermediateCert(0).PEM()))
	return pool
}

// Close stops the CA, as one gone away does.
func (c *CA) Close() { c.server.Close() }
