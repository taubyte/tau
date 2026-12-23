package acmetest_test

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
)

// directory is the status the CA's directory answers with, over TLS trusting only
// what ACME says to.
func directory(t *testing.T, c *acmetest.CA) (int, error) {
	t.Helper()
	cfg := c.ACME()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(cfg.RootCA)))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}}}
	defer client.CloseIdleConnections()
	res, err := client.Get(cfg.Directory)
	if err != nil {
		return 0, err
	}
	res.Body.Close()
	return res.StatusCode, nil
}

func TestTheDirectoryAnswersOnceItIsToldWhereToValidate(t *testing.T) {
	c := acmetest.Start(t, acmetest.Config{EAB: map[string]string{"kid": "aGVsbG8"}})
	require.True(t, c.ACME().Enabled)

	status, err := directory(t, c)
	require.NoError(t, err)
	require.Equal(t, http.StatusServiceUnavailable, status, "no validation authority yet")

	c.Validate(1, "127.0.0.1:1")
	status, err = directory(t, c)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, status)

	require.NotNil(t, c.Roots(t))
	require.NotNil(t, c.Intermediates(t))

	c.Close()
	_, err = directory(t, c)
	require.Error(t, err, "a closed CA answers nothing")
}
