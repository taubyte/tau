package cm

import (
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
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

// uploaded is a project's certificate id uploaded through control, for names.
func uploaded(project, id string, names ...string) cmclient.Declared {
	d := cmclient.Declared{Project: project, ID: id, Provided: true}
	for _, n := range names {
		d.Names = append(d.Names, cmclient.DeclaredName{Name: n})
	}
	return d
}

// certificateOf is the id of the i-th certificate a test uploads afresh.
func certificateOf(i int) string {
	return fmt.Sprintf("0190f3a4-7c1e-7d2a-9b3c-4d5e6f71%04x", i)
}

func TestAnUploadIsKeptOnlyWhenItFits(t *testing.T) {
	f := newFleet(t, 1, false)
	n := f.node(t)
	kept := cmclient.New(n).Kept()
	t.Cleanup(func() { kept.Close() })
	ref := &cmv1.CertificateRef{Project: projectID, Id: certificateID}
	www, api := "www."+customZone, "api."+customZone
	hour := time.Hour
	now := time.Now()
	upload := func(ref *cmv1.CertificateRef, chain, key []byte, names []string) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return kept.Upload(t.Context(), ref, chain, key, names) })
	}
	held := func(ref *cmv1.CertificateRef, provided bool) (*cmv1.Issued, error) {
		return rpctest.Again(t, func() (*cmv1.Issued, error) { return kept.Held(t.Context(), ref, provided) })
	}
	c := f.client(t)
	forCertificate := func(d cmclient.Declared) (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) { return c.ForCertificate(t.Context(), d) })
	}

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
			_, err := upload(c.ref, c.chain, c.key, c.names)
			require.ErrorIs(t, err, cmclient.ErrUnfit)
			require.ErrorContains(t, err, c.says)
		})
	}
	require.Zero(t, f.heldRows(t, projectID, certificateID), "nothing refused is kept")

	// An upload whose answer the network lost is sent again, and kept again: the rows
	// of a run the network between the uploader and cm faulted say nothing of how many
	// an upload keeps, and it runs again on a certificate of its own.
	fits := func(id string) bool {
		since := f.mn.Faulted(n.ID(), f.cms[0].ID())
		intact := func() bool { return f.mn.Faulted(n.ID(), f.cms[0].ID()) == since }
		ref := &cmv1.CertificateRef{Project: projectID, Id: id}
		now := f.Now()
		chain, key := leafOf(t, now.Add(-hour), now.Add(hour), www, "*."+customZone)

		// ONE THAT FITS is kept, its chain alone, a wildcard covering one label.
		pasted := append(append([]byte(nil), chain...), key...)
		got, err := upload(ref, pasted, key, []string{www, api})
		require.NoError(t, err)
		require.Equal(t, chain, got.GetChain(), "a key pasted into the chain is not kept with it")
		require.Equal(t, []string{"*." + customZone, www}, got.GetNames())
		require.True(t, got.GetProvided())
		if !intact() {
			return false
		}
		require.Equal(t, 1, f.heldRows(t, projectID, id))

		read, err := held(ref, true)
		require.NoError(t, err)
		require.Equal(t, chain, read.GetChain())
		_, err = held(ref, false)
		require.ErrorIs(t, err, cmclient.ErrNotKept, "it was uploaded, not ordered")
		_, err = held(&cmv1.CertificateRef{Project: otherID, Id: id}, true)
		require.ErrorIs(t, err, cmclient.ErrNotKept, "another project's is its own")
		_, err = held(&cmv1.CertificateRef{Project: "not a project", Id: id}, true)
		require.Error(t, err)

		// IT IS SERVED with its key for the names a deployment declares, while it
		// covers them all; a node serving it is told of a newer one.
		cert, err := forCertificate(uploaded(projectID, id, www, api))
		require.NoError(t, err)
		require.Equal(t, chain, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}))
		_, err = forCertificate(uploaded(projectID, id, www, "deep.api."+customZone))
		require.ErrorContains(t, err, "does not cover deep.api."+customZone)
		_, err = forCertificate(uploaded(otherID, id, www))
		require.ErrorContains(t, err, "nothing is uploaded for it")

		newer, newerKey := leafOf(t, now.Add(-hour), now.Add(2*hour), www, api)
		_, err = upload(ref, newer, newerKey, []string{www, api})
		require.NoError(t, err)
		// Held is what the client holds on a live session, which a fault ends: it is
		// read on the sample that served the newer one.
		require.Eventually(t, func() bool {
			cert, err := c.ForCertificate(t.Context(), uploaded(projectID, id, www, api))
			return err == nil && string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})) == string(newer) &&
				slices.Contains(c.Held(), www)
		}, 10*time.Second, 20*time.Millisecond, "the newest upload is the one served")

		// AN EXPIRED ONE is dropped with its key once another is kept.
		f.advance(90 * time.Minute)
		last, lastKey := leafOf(t, now.Add(-hour), now.Add(3*hour), www, api)
		_, err = upload(ref, last, lastKey, []string{www, api})
		require.NoError(t, err)
		if !intact() {
			return false
		}
		require.Equal(t, 2, f.heldRows(t, projectID, id), "the first expired and is gone")
		return true
	}
	for i := 0; !fits(certificateOf(i)); i++ {
	}
}

func TestAFollowerHandsAnUploadToTheLeader(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.nodes[1]
	chain, key := leafOf(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), "www."+customZone)
	// An upload the leader kept and whose answer the network lost is sent again and
	// kept again: it is counted only on a run the network between the two carried
	// whole, and runs again on a certificate of its own.
	var ref *cmv1.CertificateRef
	for i := 0; ; i++ {
		ref = &cmv1.CertificateRef{Project: projectID, Id: certificateOf(i)}
		since := f.mn.Faulted(follower.host.ID(), leader.host.ID())
		res, err := rpctest.Again(t, func() (*connect.Response[cmv1.Issued], error) {
			return handler{follower}.Upload(t.Context(), connect.NewRequest(&cmv1.UploadRequest{Certificate: ref, Chain: chain, Key: key, Names: []string{"www." + customZone}}))
		})
		require.NoError(t, err)
		require.True(t, res.Msg.GetProvided())
		if f.mn.Faulted(follower.host.ID(), leader.host.ID()) == since {
			require.Equal(t, 1, f.heldRows(t, projectID, ref.GetId()))
			break
		}
	}

	read, err := rpctest.Again(t, func() (*connect.Response[cmv1.Issued], error) {
		return handler{follower}.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Certificate: ref, Provided: true}))
	})
	require.NoError(t, err)
	require.Equal(t, chain, read.Msg.GetChain(), "and any node reads it")

	c := f.client(t)
	served, err := rpctest.Again(t, func() (tls.Certificate, error) {
		return c.ForCertificate(t.Context(), uploaded(projectID, ref.GetId(), "www."+customZone))
	})
	require.NoError(t, err)
	pair, err := tls.X509KeyPair(chain, key)
	require.NoError(t, err)
	require.Equal(t, pair.Certificate[0], served.Certificate[0])
}
