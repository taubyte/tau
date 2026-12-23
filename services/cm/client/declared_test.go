package client_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/specs"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/cm/client"
)

const (
	project            = "09b83a85-a957-8020-b4be-3f4bc085572b"
	exampleCertificate = "acf7165f-ade1-4fc1-b70e-917c900b3cb8"
	exampleZone        = "ef9d2190-bc23-8f1f-b2bd-795167dbb307"
)

// basic is the basic fixture as a deployment runs it.
func basic(t *testing.T) *specs.Project {
	t.Helper()
	comp, err := schema.New(schema.WithLocal("../../../pkg/tcc/taubyte/v2/fixtures/basic"), schema.WithBranch("main"), schema.WithProject(project))
	require.NoError(t, err)
	obj, _, err := comp.Compile(t.Context())
	require.NoError(t, err)
	c, err := specs.Map(obj)
	require.NoError(t, err)
	b, err := specs.Encode(c)
	require.NoError(t, err)
	p, err := specs.Load(b)
	require.NoError(t, err)
	return p
}

func TestACertificateIsAskedForWithEachNameInItsZone(t *testing.T) {
	d, err := client.DeclaredOf(project, basic(t), exampleCertificate)
	require.NoError(t, err)
	require.Equal(t, client.Declared{Project: project, ID: exampleCertificate, Names: []client.DeclaredName{
		{Name: "*.example.com", Zone: "example.com"},
		{Name: "example.com", Zone: "example.com"},
	}}, d)
	require.Equal(t, []string{"*.example.com", "example.com"}, d.Bare())
	require.Equal(t, &cmv1.CertificateRef{Project: project, Id: exampleCertificate}, d.Ref())
	req := d.Request()
	require.Equal(t, exampleCertificate, req.GetCertificate().GetId())
	require.False(t, req.GetProvided())
	require.Len(t, req.GetNames(), 2)
	require.Equal(t, "example.com", req.GetNames()[1].GetZone())

	_, err = client.DeclaredOf(project, basic(t), exampleZone)
	require.ErrorIs(t, err, client.ErrUndeclared, "a zone is no certificate")
	_, err = client.DeclaredOf(project, basic(t), "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081bb")
	require.ErrorIs(t, err, client.ErrUndeclared)
}

// leaf is a self-signed chain naming names, valid from notBefore to notAfter, and
// its key, both PEM.
func leaf(t *testing.T, notBefore, notAfter time.Time, names ...string) (chain, key []byte) {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: names, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &private.PublicKey, private)
	require.NoError(t, err)
	k, err := x509.MarshalPKCS8PrivateKey(private)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k})
}

func TestAWildcardIsCoveredOnlyByThatWildcard(t *testing.T) {
	now := time.Now()
	chain, _ := leaf(t, now.Add(-time.Hour), now.Add(time.Hour), "*.Example.com", "x.shop.example.com")
	block, _ := pem.Decode(chain)
	l, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	require.Empty(t, client.Uncovered(l, []string{"api.example.com", "*.example.com.", "X.shop.example.com"}))
	require.Equal(t, []string{"deep.api.example.com", "example.com", "*.shop.example.com"},
		client.Uncovered(l, []string{"deep.api.example.com", "example.com", "*.shop.example.com"}),
		"a wildcard covers one label, never its parent, and a name is no wildcard")
}

func TestAnUploadFitsOnlyAsCmKeepsIt(t *testing.T) {
	now := time.Now()
	names := []string{"example.com", "api.example.com"}
	chain, key := leaf(t, now.Add(-time.Hour), now.Add(time.Hour), names...)

	got, l, err := client.Fit(append(append([]byte(nil), key...), chain...), key, names, now)
	require.NoError(t, err)
	require.Equal(t, chain, got, "a key pasted into the chain is left out")
	require.Equal(t, names, l.DNSNames)

	_, _, err = client.Fit(chain, key, names, now.Add(-2*time.Hour))
	require.ErrorIs(t, err, client.ErrUnfit)
	require.ErrorContains(t, err, "not valid until")
	_, _, err = client.Fit(chain, key, names, now.Add(2*time.Hour))
	require.ErrorContains(t, err, "expired at")
	_, _, err = client.Fit(chain, key, []string{"shop.example.com"}, now)
	require.ErrorContains(t, err, "does not cover shop.example.com")
	_, other := leaf(t, now.Add(-time.Hour), now.Add(time.Hour), names...)
	_, _, err = client.Fit(chain, other, names, now)
	require.ErrorContains(t, err, "private key of its leaf")
}
