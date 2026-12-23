package deploy_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/services/builder/deploy"
	cm "github.com/taubyte/tau/services/cm/client"
)

// exampleCertificate is the basic fixture's certificate, for every name in its zone.
const exampleCertificate = "acf7165f-ade1-4fc1-b70e-917c900b3cb8"

// uploads is what cm holds for a project's provided certificates: one chain for
// each, nothing, or a failure.
type uploads struct {
	chain []byte
	err   error
	asked []*cmv1.CertificateRef
}

func (u *uploads) Held(_ context.Context, ref *cmv1.CertificateRef, provided bool) (*cmv1.Issued, error) {
	u.asked = append(u.asked, ref)
	switch {
	case u.err != nil:
		return nil, u.err
	case u.chain == nil || !provided:
		return nil, cm.ErrNotKept
	}
	return &cmv1.Issued{Chain: u.chain, Certificate: ref, Provided: true}, nil
}

// chainFor is a self-signed chain naming names.
func chainFor(t *testing.T, names ...string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// providing is the basic fixture with its certificate provided rather than ordered.
func providing(t *testing.T) string {
	t.Helper()
	dir := fixture(t, basicFixture)
	path := filepath.Join(dir, "certificate", "example-com.yaml")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(b, []byte("source: provided\n")...), 0o644))
	return dir
}

func TestAProvidedCertificateNothingIsUploadedForDeploysAndSaysSo(t *testing.T) {
	held := &uploads{}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(held)), work(), &log))
	require.Contains(t, log.String(), "certificate /example-com is provided, and nothing is uploaded for it yet")
	require.NotEmpty(t, log.deployed)
	require.Equal(t, shopID, held.asked[0].GetProject())
	require.Equal(t, exampleCertificate, held.asked[0].GetId())
}

func TestAProvidedCertificateWhoseUploadCoversItsNamesDeploys(t *testing.T) {
	held := &uploads{chain: chainFor(t, "example.com", "*.example.com")}
	var log out
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(held)), work(), &log))
	require.NotContains(t, log.String(), "nothing is uploaded")
	require.NotEmpty(t, log.deployed)
}

// A deploy declaring names past what was uploaded is refused: they would fail
// their handshakes the moment it published.
func TestAProvidedCertificateWhoseUploadMissesANameIsRefused(t *testing.T) {
	held := &uploads{chain: chainFor(t, "example.com")}
	var log out
	err := pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(held)), work(), &log)
	require.ErrorIs(t, err, deploy.ErrUncovered)
	require.ErrorContains(t, err, "does not cover *.example.com")
	require.ErrorContains(t, err, "tau certificate upload")
	require.Empty(t, log.deployed)
}

func TestWhatAProvidedCertificateCannotDeployWithout(t *testing.T) {
	err := pushed(t.Context(), builder(t, &checkout{dir: providing(t)}), work(), &out{})
	require.ErrorIs(t, err, deploy.ErrNotServed, "nothing reads what cm holds")

	err = pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(&uploads{err: errors.New("cm is out")})), work(), &out{})
	require.ErrorContains(t, err, "cm is out")

	err = pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(&uploads{chain: []byte("not pem")})), work(), &out{})
	require.ErrorContains(t, err, "cm holds no chain for it")

	broken := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})
	err = pushed(t.Context(), builder(t, &checkout{dir: providing(t)}, deploy.WithCertificates(&uploads{chain: broken})), work(), &out{})
	require.Error(t, err)

	_, err = deploy.New(deploy.WithCertificates(nil))
	require.ErrorContains(t, err, "certificates must not be nil")
}

// An ordered certificate is cm's to order, and nothing is asked of it at deploy.
func TestAnOrderedCertificateAsksNothingAtDeploy(t *testing.T) {
	held := &uploads{}
	require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithCertificates(held)), work(), &out{}))
	require.Empty(t, held.asked)
}
