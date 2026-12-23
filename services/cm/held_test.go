package cm

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/certificate/acme"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

// leafOf is a self-signed chain naming names, valid from notBefore to notAfter, and
// its key, both PEM.
func leafOf(t *testing.T, notBefore, notAfter time.Time, names ...string) (chain, key []byte) {
	t.Helper()
	signer, keyPEM, err := acme.MintKey()
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, DNSNames: names, NotBefore: notBefore, NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, signer.Public(), signer)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
}

// uploaded is a project certificate uploaded through control, for names.
func uploaded(project string, names ...string) cmclient.Declared {
	d := cmclient.Declared{Project: project, ID: certificateID, Provided: true}
	for _, n := range names {
		d.Names = append(d.Names, cmclient.DeclaredName{Name: n})
	}
	return d
}

func TestAnUploadIsKeptOnlyWhenItFits(t *testing.T) {
	f := newFleet(t, 1, false)
	kept := cmclient.New(f.node(t)).Kept()
	t.Cleanup(func() { kept.Close() })
	ref := &cmv1.CertificateRef{Project: projectID, Id: certificateID}
	www, api := "www."+customZone, "api."+customZone
	hour := time.Hour
	now := time.Now()

	chain, key := leafOf(t, now.Add(-hour), now.Add(hour), www, "*."+customZone)
	_, otherKey := leafOf(t, now.Add(-hour), now.Add(hour), www)
	expired, expiredKey := leafOf(t, now.Add(-2*hour), now.Add(-hour), www)
	early, earlyKey := leafOf(t, now.Add(hour), now.Add(2*hour), www)
	type refused struct {
		name       string
		ref        *cmv1.CertificateRef
		chain, key []byte
		names      []string
		says       string
	}
	for _, c := range []refused{
		{"a leaf missing a name", ref, chain, key, []string{www, "deep.api." + customZone}, "does not cover deep.api." + customZone},
		{"a key that is not the leaf's", ref, chain, otherKey, []string{www}, "private key of its leaf"},
		{"a leaf that expired", ref, expired, expiredKey, []string{www}, "it expired at"},
		{"a leaf not valid yet", ref, early, earlyKey, []string{www}, "it is not valid until"},
		{"no chain at all", ref, nil, key, []string{www}, "not a PEM chain"},
		{"a certificate with no project", &cmv1.CertificateRef{Id: certificateID}, chain, key, []string{www}, "a project's certificate is its project id"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := kept.Upload(t.Context(), c.ref, c.chain, c.key, c.names)
			require.ErrorIs(t, err, cmclient.ErrUnfit)
			require.ErrorContains(t, err, c.says)
		})
	}
	require.Zero(t, f.heldRows(t, projectID, certificateID), "nothing refused is kept")

	// ONE THAT FITS is kept, its chain alone, a wildcard covering one label.
	pasted := append(append([]byte(nil), chain...), key...)
	got, err := kept.Upload(t.Context(), ref, pasted, key, []string{www, api})
	require.NoError(t, err)
	require.Equal(t, chain, got.GetChain(), "a key pasted into the chain is not kept with it")
	require.Equal(t, []string{"*." + customZone, www}, got.GetNames())
	require.True(t, got.GetProvided())
	require.Equal(t, 1, f.heldRows(t, projectID, certificateID))

	read, err := kept.Held(t.Context(), ref, true)
	require.NoError(t, err)
	require.Equal(t, chain, read.GetChain())
	_, err = kept.Held(t.Context(), ref, false)
	require.ErrorIs(t, err, cmclient.ErrNotKept, "it was uploaded, not ordered")
	_, err = kept.Held(t.Context(), &cmv1.CertificateRef{Project: otherID, Id: certificateID}, true)
	require.ErrorIs(t, err, cmclient.ErrNotKept, "another project's is its own")
	_, err = kept.Held(t.Context(), &cmv1.CertificateRef{Project: "not a project", Id: certificateID}, true)
	require.Error(t, err)

	// IT IS SERVED with its key for the names a deployment declares, while it covers
	// them all; a node serving it is told of a newer one.
	c := f.client(t)
	cert, err := c.ForCertificate(t.Context(), uploaded(projectID, www, api))
	require.NoError(t, err)
	require.Equal(t, chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
	_, err = c.ForCertificate(t.Context(), uploaded(projectID, www, "deep.api."+customZone))
	require.ErrorContains(t, err, "does not cover deep.api."+customZone)
	_, err = c.ForCertificate(t.Context(), uploaded(otherID, www))
	require.ErrorContains(t, err, "nothing is uploaded for it")

	newer, newerKey := leafOf(t, now.Add(-hour), now.Add(2*hour), www, api)
	_, err = kept.Upload(t.Context(), ref, newer, newerKey, []string{www, api})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		cert, err := c.ForCertificate(t.Context(), uploaded(projectID, www, api))
		return err == nil && string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})) == string(newer)
	}, 10*time.Second, 20*time.Millisecond, "the newest upload is the one served")
	require.Contains(t, c.Held(), www)

	// AN EXPIRED ONE is dropped with its key once another is kept.
	f.advance(90 * time.Minute)
	last, lastKey := leafOf(t, now.Add(-hour), now.Add(3*hour), www, api)
	_, err = kept.Upload(t.Context(), ref, last, lastKey, []string{www, api})
	require.NoError(t, err)
	require.Equal(t, 2, f.heldRows(t, projectID, certificateID), "the first expired and is gone")
}

func TestAFollowerHandsAnUploadToTheLeader(t *testing.T) {
	f := newFleet(t, 2, false)
	chain, key := leafOf(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "www."+customZone)
	ref := &cmv1.CertificateRef{Project: projectID, Id: certificateID}
	res, err := handler{f.nodes[1]}.Upload(t.Context(), connect.NewRequest(&cmv1.UploadRequest{Certificate: ref, Chain: chain, Key: key, Names: []string{"www." + customZone}}))
	require.NoError(t, err)
	require.True(t, res.Msg.GetProvided())
	require.Equal(t, 1, f.heldRows(t, projectID, certificateID))

	read, err := handler{f.nodes[1]}.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Certificate: ref, Provided: true}))
	require.NoError(t, err)
	require.Equal(t, chain, read.Msg.GetChain(), "and any node reads it")

	served, err := f.client(t).ForCertificate(t.Context(), uploaded(projectID, "www."+customZone))
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(chain, key)
	require.NoError(t, err)
	require.Equal(t, pair.Certificate[0], served.Certificate[0])
}
