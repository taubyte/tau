package certificate

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// halves is a certificate for name and its key, both PEM.
func halves(t *testing.T, name string) (chain, key string) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{name},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &private.PublicKey, private)
	require.NoError(t, err)
	marshalled, err := x509.MarshalECPrivateKey(private)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: marshalled}))
}

func TestANameUnderTheZoneIsBelowItAndNeverTheZoneItself(t *testing.T) {
	require.True(t, Under("tau.example.io", "API.shop.TAU.example.io"))
	require.False(t, Under("tau.example.io", "shop.example.com"))
	require.False(t, Under("tau.example.io", "tau.example.io"), "the zone is not under itself")
	require.False(t, Under("tau.example.io", "eviltau.example.io"), "a name ending the same way is not under it")
	require.False(t, Under("", "a.tau.example.io"), "a cloud that knows no zone of its own has nothing under it")
}

func TestOneSecretHoldsBothHalves(t *testing.T) {
	chain, key := halves(t, "shop.example.com")

	for _, blob := range []string{chain + key, key + chain} {
		cert, err := KeyPair([]byte(blob))
		require.NoError(t, err)
		require.NotEmpty(t, cert.Certificate)
	}

	_, err := KeyPair([]byte(chain))
	require.ErrorIs(t, err, ErrNoKey)
	_, err = KeyPair([]byte(key))
	require.ErrorIs(t, err, ErrNoChain)
	_, err = KeyPair([]byte("not pem at all"))
	require.ErrorIs(t, err, ErrNoChain)

	_, otherKey := halves(t, "other.example.com")
	_, err = KeyPair([]byte(chain + otherKey))
	require.Error(t, err, "a key that is not the chain's is no certificate")
}
