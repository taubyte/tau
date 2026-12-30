package control

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	controlv1 "github.com/taubyte/tau/pkg/proto/gen/tau/control/v1"
	authclient "github.com/taubyte/tau/services/auth/client"
	cm "github.com/taubyte/tau/services/cm/client"
)

// pair is a self-signed chain naming names, and its key, both PEM.
func pair(t *testing.T, names ...string) (chain, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &private.PublicKey, private)
	require.NoError(t, err)
	k, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k})
}

func upload(chain, key []byte) *controlv1.UploadCertificateRequest {
	return &controlv1.UploadCertificateRequest{Project: testProject, Certificate: exampleCertificate, Chain: chain, Key: key}
}

// An admin uploads a provided certificate covering every name each environment
// declares it for; cm then serves it, and a viewer reads it back without its key.
func TestAnAdminUploadsAProvidedCertificate(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{testProject + "/prod": shopCompiled(t, true), testProject + "/staging": shopCompiled(t, true)})
	h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Admin)

	narrow, narrowKey := pair(t, "example.com")
	_, err := sent(t, h.certificates.Upload, testToken, upload(narrow, narrowKey))
	require.Equal(t, connect.CodeInvalidArgument, codeOf(err))
	require.ErrorContains(t, err, "does not cover *.example.com", "the caller is told what is missing")
	_, other := pair(t, "example.com", "*.example.com")
	_, err = sent(t, h.certificates.Upload, testToken, upload(narrow, other))
	require.Equal(t, connect.CodeInvalidArgument, codeOf(err), "a key that is not the leaf's")

	chain, key := pair(t, "example.com", "*.example.com")
	got, err := sent(t, h.certificates.Upload, testToken, upload(chain, key))
	require.NoError(t, err)
	require.Equal(t, exampleCertificate, got.Msg.GetCertificate())
	require.Equal(t, []string{"*.example.com", "example.com"}, got.Msg.GetNames())
	require.Equal(t, chain, got.Msg.GetChain())

	kept := cm.New(h.in).Kept()
	t.Cleanup(func() { kept.Close() })
	held, err := rpctest.Again(t, func() (*cmv1.Issued, error) {
		return kept.Held(t.Context(), &cmv1.CertificateRef{Project: testProject, Id: exampleCertificate}, true)
	})
	require.NoError(t, err)
	require.Equal(t, chain, held.GetChain())
	require.True(t, held.GetProvided())

	read, err := sent(t, h.domains.Certificate, testToken, &controlv1.CertificateRef{Project: testProject, Environment: "staging", Name: "api.example.com"})
	require.NoError(t, err)
	require.Equal(t, chain, read.Msg.GetChain())
}

func TestWhatAnUploadRefuses(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{testProject + "/prod": shopCompiled(t, true), testProject + "/staging": shopCompiled(t, false)})
	h.claiming(t)
	chain, key := pair(t, "example.com", "*.example.com")

	h.links.Grant(testProject, testUser, authclient.Contributor)
	_, err := sent(t, h.certificates.Upload, testToken, upload(chain, key))
	require.Equal(t, connect.CodeNotFound, codeOf(err), "only an admin uploads")
	_, err = h.certificates.Upload(t.Context(), as("", upload(chain, key)))
	require.Equal(t, connect.CodeUnauthenticated, codeOf(err))

	h.links.Grant(testProject, testUser, authclient.Admin)
	_, err = sent(t, h.certificates.Upload, testToken, upload(chain, key))
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))
	require.ErrorContains(t, err, "environment staging orders certificate", "one environment orders it from acme")

	undeclared := upload(chain, key)
	undeclared.Certificate = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081bb"
	_, err = sent(t, h.certificates.Upload, testToken, undeclared)
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))
	require.ErrorContains(t, err, "no environment of the project declares certificate")
}

func TestAnUploadBeforeAnyDeploymentIsRefused(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, nil)
	h.claiming(t)
	h.links.Grant(testProject, testUser, authclient.Admin)
	chain, key := pair(t, "example.com", "*.example.com")
	_, err := sent(t, h.certificates.Upload, testToken, upload(chain, key))
	require.Equal(t, connect.CodeFailedPrecondition, codeOf(err))
	require.ErrorContains(t, err, "deploy its declaration, then upload it")
}

func TestAnUploadWithNoCMIsUnavailable(t *testing.T) {
	h := newHarness(t, Config{})
	h.publishing(t, map[string]string{testProject + "/prod": shopCompiled(t, true)})
	h.links.Grant(testProject, testUser, authclient.Admin)
	chain, key := pair(t, "example.com", "*.example.com")
	_, err := h.certificates.Upload(t.Context(), as(testToken, upload(chain, key)))
	require.Equal(t, connect.CodeUnavailable, codeOf(err))
}
