package cm

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/samyfodil/musql/boost"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	cmclient "github.com/taubyte/tau/services/cm/client"
)

const (
	projectID  = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708192"
	otherID    = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f708193"
	customZone = "shop.test"
)

// records is a DNS zone a test writes TXT records into.
type records struct {
	mu sync.Mutex
	m  map[string][]string
}

func (r *records) set(name string, values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.m[name] = values
}

func (r *records) LookupTXT(_ context.Context, name string) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.m[name]
	if !ok {
		return nil, errors.New("no such host")
	}
	return v, nil
}

func (f *fleet) domains(t *testing.T) *cmclient.Domains {
	t.Helper()
	d := cmclient.New(f.node(t)).Domains()
	t.Cleanup(func() { d.Close() })
	f.connect(t)
	return d
}

func (f *fleet) publish(t *testing.T, c *cmv1.DomainClaim) {
	t.Helper()
	require.Equal(t, "txt", c.GetType())
	f.txt.set(c.GetEntry(), c.GetToken())
}

// claimOf is what d answers a claim with, asked again while the answer is one its
// caller sends again.
func claimOf(t *testing.T, d *cmclient.Domains, project, fqdn string) (*cmv1.DomainClaim, error) {
	t.Helper()
	return rpctest.Again(t, func() (*cmv1.DomainClaim, error) { return d.Claim(t.Context(), project, fqdn) })
}

// proof is what d answers a proof with, asked again while the answer is one its
// caller sends again.
func proof(t *testing.T, d *cmclient.Domains, project, fqdn string) error {
	t.Helper()
	return rpctest.Sent(t, func() error { return d.Prove(t.Context(), project, fqdn) })
}

// signing is the public half of the key s signs claims with, read again while the
// read is one its caller sends again: the key is opened with the keyring's help.
func signing(t *testing.T, s *Store) ([]byte, error) {
	t.Helper()
	return rpctest.Again(t, func() ([]byte, error) {
		_, public, err := s.signingKey(t.Context())
		return public, err
	})
}

// keysOf is every domain key s checks claims against, read again while the read is
// one its caller sends again.
func keysOf(t *testing.T, s *Store) ([][]byte, error) {
	t.Helper()
	return rpctest.Again(t, func() ([][]byte, error) { return s.keys(t.Context()) })
}

// claimOn is what s answers a claim with, asked again while the answer is one its
// caller sends again.
func claimOn(t *testing.T, s *Store, fqdn, project string) (*cmv1.DomainClaim, error) {
	t.Helper()
	return rpctest.Again(t, func() (*cmv1.DomainClaim, error) { return s.claim(t.Context(), fqdn, project) })
}

func TestAClaimInTheTXTRecordProvesTheDomain(t *testing.T) {
	f := newFleet(t, 2, false)
	d := f.domains(t)

	require.ErrorIs(t, proof(t, d, projectID, customZone), cmclient.ErrUnproven, "nothing is claimed yet")

	c, err := claimOf(t, d, projectID, "Shop.Test.")
	require.NoError(t, err)
	require.Equal(t, claimEntry(projectID, customZone), c.GetEntry())
	require.ErrorIs(t, proof(t, d, projectID, customZone), cmclient.ErrUnproven, "the record is not set")

	f.publish(t, c)
	require.NoError(t, proof(t, d, projectID, customZone))
	require.ErrorIs(t, proof(t, d, otherID, customZone), cmclient.ErrUnproven, "another project's record is at another name")
	f.txt.set(otherID[:8]+"."+customZone, c.GetToken())
	require.ErrorIs(t, proof(t, d, otherID, customZone), cmclient.ErrUnproven, "a claim is for one project")
	require.ErrorIs(t, proof(t, d, "not a cid", customZone), cmclient.ErrUnproven)

	// EVERY NODE SIGNS WITH THE CLOUD'S KEY: a claim signed by the second node
	// proves too, and there is one key to check it against.
	second, err := claimOn(t, f.nodes[1], "other.test", projectID)
	require.NoError(t, err)
	f.publish(t, second)
	require.NoError(t, proof(t, d, projectID, "other.test"))
	keys, err := keysOf(t, f.nodes[0])
	require.NoError(t, err)
	require.Len(t, keys, 1)
	mine, err := signing(t, f.nodes[0])
	require.NoError(t, err)
	theirs, err := signing(t, f.nodes[1])
	require.NoError(t, err)
	require.Equal(t, mine, theirs)

	// A CHILD NEEDS NO RECORD OF ITS OWN, and another project's is refused,
	// its own record or not.
	require.NoError(t, proof(t, d, projectID, "eu."+customZone))
	require.NoError(t, proof(t, d, projectID, "www.eu."+customZone))
	child, err := claimOf(t, d, otherID, "eu."+customZone)
	require.NoError(t, err)
	f.publish(t, child)
	err = proof(t, d, otherID, "eu."+customZone)
	require.ErrorIs(t, err, cmclient.ErrUnproven)
	require.ErrorContains(t, err, "is proven to be another project's")

	// THE RECORD GONE IS THE ZONE LOST, for the child too, and the next
	// owner's proof then takes it.
	f.txt.set(c.GetEntry(), "garbage")
	require.ErrorIs(t, proof(t, d, projectID, "eu."+customZone), cmclient.ErrUnproven)
	require.ErrorIs(t, proof(t, d, projectID, customZone), cmclient.ErrUnproven)
	_, held, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, held)
	require.NoError(t, proof(t, d, otherID, "eu."+customZone), "released, the child is the next owner's")

	f.txt.set(claimEntry(projectID, "garbage.test"), "garbage")
	require.ErrorIs(t, proof(t, d, projectID, "garbage.test"), cmclient.ErrUnproven)
}

func TestTheFirstProofOfAZoneOwnsIt(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	put := func(zone, project string, at int64, outcome string) {
		require.NoError(t, s.commit(t.Context(), func(tx *boost.Tx) ([]string, error) {
			_, err := tx.Exec(t.Context(), `INSERT INTO proofs (zone, project, outcome, at) VALUES (?, ?, ?, ?)
				ON CONFLICT (zone, project) DO UPDATE SET outcome = excluded.outcome, at = excluded.at`, zone, project, outcome, at)
			return nil, err
		}))
	}
	owner := func(zone string) (string, bool) {
		o, ok, err := s.provenOwner(t.Context(), zone)
		require.NoError(t, err)
		return o, ok
	}
	_, ok := owner("a.test")
	require.False(t, ok, "before anything is written, nothing is proven")

	// TWO STANDING PROVEN, as no commit writes but a race might once have: the first
	// proven owns it, the project id breaking a tie.
	put("a.test", otherID, 2, outcomeProven)
	put("a.test", projectID, 1, outcomeProven)
	o, ok := owner("a.test")
	require.True(t, ok)
	require.Equal(t, projectID, o)
	put("a.test", projectID, 3, outcomeLost)
	o, _ = owner("a.test")
	require.Equal(t, otherID, o, "lost, the other one owns it")
	put("b.test", otherID, 1, outcomeProven)
	put("b.test", projectID, 1, outcomeProven)
	o, _ = owner("b.test")
	require.Equal(t, min(projectID, otherID), o)

	// A PROOF STANDS only while no other project stands proven on the zone or above
	// it, decided in the commit that records it.
	require.NoError(t, s.record(t.Context(), "c.test", projectID, outcomeProven))
	require.ErrorIs(t, s.record(t.Context(), "c.test", otherID, outcomeProven), cmclient.ErrUnproven)
	require.ErrorIs(t, s.record(t.Context(), "eu.c.test", otherID, outcomeProven), cmclient.ErrUnproven)
	require.NoError(t, s.record(t.Context(), "c.test", otherID, outcomeLost), "a loss is recorded whoever owns it")
	o, _ = owner("c.test")
	require.Equal(t, projectID, o)

	require.Equal(t, []string{"test.example", "a.test.example"}, ancestors("a.test.example")[0:2])
	require.ErrorIs(t, s.prove(t.Context(), "not a cid", "a.test"), cmclient.ErrUnproven)
}

func TestWhatAClaimRefuses(t *testing.T) {
	f := newFleet(t, 1, false)
	d := f.domains(t)
	_, err := claimOf(t, d, "not a cid", customZone)
	require.ErrorIs(t, err, ErrBadClaim)
	_, err = claimOf(t, d, projectID, "")
	require.ErrorIs(t, err, ErrBadClaim)

	none := cmclient.New(servicetest.New(t, f.mn)).Domains()
	t.Cleanup(func() { none.Close() })
	_, err = none.Claim(t.Context(), projectID, customZone)
	require.ErrorIs(t, err, cmclient.ErrNoPeers)
	require.ErrorIs(t, none.Prove(t.Context(), projectID, customZone), cmclient.ErrNoPeers)

	// A CM NODE DISCOVERY STILL NAMES AND THAT HAS GONE answers nothing.
	alone := servicetest.New(t, f.mn)
	servicetest.Gone(t, f.mn, alone, f.mn.Mock(t.Context()), Protocol)
	gone := cmclient.New(alone).Domains()
	t.Cleanup(func() { gone.Close() })
	_, err = gone.Claim(t.Context(), projectID, customZone)
	require.Error(t, err)
	require.ErrorIs(t, gone.Prove(t.Context(), projectID, customZone), cmclient.ErrUnproven)

	// A DATABASE THAT FAILS signs nothing and checks against nothing.
	on := cmOn(t, f.mn, f.ring)
	closed := database(t, on.Peer(), nil)
	broken, err := Open(on, closed, f.cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { broken.Close() })
	require.NoError(t, closed.Close())
	_, err = broken.claim(t.Context(), customZone, projectID)
	require.Error(t, err)
	_, err = broken.keys(t.Context())
	require.Error(t, err)

	// A KEPT VERSION THAT IS NOT A KEY is refused, not signed past; and a cloud with
	// no key kept yet has nothing to check a claim against until one is minted.
	fresh := cmOn(t, f.mn, f.ring)
	garbled, err := Open(fresh, database(t, fresh.Peer(), nil), f.cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { garbled.Close() })
	require.NoError(t, rpctest.Sent(t, func() error {
		return garbled.secrets.Set(t.Context(), cloudKey, DomainSecret+"/00000000000000000001-bad", []byte("not a key"))
	}))
	_, err = claimOn(t, garbled, customZone, projectID)
	require.ErrorContains(t, err, "not PEM")
	other := cmOn(t, f.mn, f.ring)
	keyless, err := Open(other, database(t, other.Peer(), nil), f.cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { keyless.Close() })
	held, err := keysOf(t, keyless)
	require.NoError(t, err)
	require.Empty(t, held)
	_, err = claimOn(t, keyless, customZone, projectID)
	require.NoError(t, err, "the first claim mints the cloud's domain key")
	held, err = keysOf(t, keyless)
	require.NoError(t, err)
	require.Len(t, held, 1)

	local := cmclient.New(f.cms[0]).Domains()
	t.Cleanup(func() { local.Close() })
	_, err = claimOf(t, local, projectID, customZone)
	require.NoError(t, err, "a cm node answers its own")
}

// ordered is a project certificate cm orders, for names each in customZone.
func ordered(project string, names ...string) cmclient.Declared {
	d := cmclient.Declared{Project: project, ID: certificateID}
	for _, n := range names {
		d.Names = append(d.Names, cmclient.DeclaredName{Name: n, Zone: customZone})
	}
	return d
}

const certificateID = "0190f3a4-7c1e-7d2a-9b3c-4d5e6f7081aa"

func TestAProjectCertificateIsOrderedForExactlyItsNamesOnceProven(t *testing.T) {
	f := newFleet(t, 1, false)
	d := f.domains(t)
	www, api := "www."+customZone, "api."+customZone

	c := f.client(t)
	f.http01.Store(c)
	forCertificate := func(c *cmclient.Certificates, d cmclient.Declared) (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) { return c.ForCertificate(t.Context(), d) })
	}

	outside := ordered(projectID, www)
	outside.Names = append(outside.Names, cmclient.DeclaredName{Name: "www.elsewhere.test", Zone: customZone})
	_, err := forCertificate(c, outside)
	require.ErrorIs(t, err, cmclient.ErrBadCertificate, "a name outside the zone given for it")
	_, err = forCertificate(c, cmclient.Declared{Project: projectID, ID: certificateID})
	require.ErrorIs(t, err, cmclient.ErrBadCertificate, "an ordered certificate naming nothing")
	_, err = forCertificate(c, ordered(projectID, www))
	require.ErrorIs(t, err, cmclient.ErrUnproven)
	require.Zero(t, f.heldRows(t, projectID, certificateID), "nothing is ordered for an unproven zone")

	claim, err := claimOf(t, d, projectID, customZone)
	require.NoError(t, err)
	f.publish(t, claim)

	// ONE ORDER COVERS EVERY NAME the certificate declares, and names nothing else.
	cert, err := forCertificate(c, ordered(projectID, www, api))
	require.NoError(t, err)
	f.verify(t, cert, www)
	f.verify(t, cert, api)
	require.ElementsMatch(t, []string{www, api}, cert.Leaf.DNSNames)
	require.Equal(t, 1, f.heldRows(t, projectID, certificateID))
	again, err := forCertificate(f.client(t), ordered(projectID, api, www))
	require.NoError(t, err)
	require.Equal(t, cert.Certificate[0], again.Certificate[0], "another node is handed the same one")
	require.Equal(t, 1, f.heldRows(t, projectID, certificateID))

	// A DEPLOYMENT DECLARING OTHER NAMES is ordered for those. It is kept a second
	// later, kept_at being in seconds: two kept in one second are equally new.
	shop := "shop." + customZone
	f.advance(time.Second)
	more, err := forCertificate(c, ordered(projectID, www, api, shop))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{www, api, shop}, more.Leaf.DNSNames)
	require.Equal(t, 2, f.heldRows(t, projectID, certificateID))

	latest, err := f.nodes[0].newestHeld(t.Context(), &cmv1.CertificateRef{Project: projectID, Id: certificateID}, false)
	require.NoError(t, err)
	require.Equal(t, []string{api, shop, www}, latest.record.GetNames())
	_, err = f.nodes[0].newestHeld(t.Context(), &cmv1.CertificateRef{Project: projectID, Id: certificateID}, true)
	require.ErrorIs(t, err, ErrNotKept, "nothing is uploaded for it")

	// A RENEWAL CHECKS AGAIN: the record gone, nothing is ordered and the
	// certificate held keeps answering until it expires.
	f.txt.set(claim.GetEntry(), "removed")
	held, err := declaredOf(ordered(projectID, www, api).Request())
	require.NoError(t, err)
	obtainFor := func() (*kept, error) {
		return rpctest.Again(t, func() (*kept, error) {
			k, _, _, err := f.nodes[0].obtainFor(t.Context(), held)
			return k, err
		})
	}
	first, err := obtainFor()
	require.NoError(t, err)
	f.advance(first.leaf.NotAfter.Sub(first.leaf.NotBefore) * 3 / 4)
	due, err := obtainFor()
	require.NoError(t, err, "the held certificate answers")
	require.Equal(t, first.leaf.Raw, due.leaf.Raw)
	renewed(t, f.nodes[0])
	require.Equal(t, 2, f.heldRows(t, projectID, certificateID), "nothing was ordered")
	_, proven, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, proven, "the loss is recorded")

	// A NAME OUTSIDE THE CLOUD'S ZONE is never ordered by name.
	_, err = c.Certificate(t.Context(), www)
	require.ErrorIs(t, err, cmclient.ErrNotZone)
	s := f.nodes[0]
	rec := &cmv1.Issued{Name: www, Chain: []byte("x"), Key: &cmv1.SecretRef{Name: "k"}}
	require.ErrorIs(t, keepErr(t, s, rec), cmclient.ErrNotZone)

	// AN ISSUED LEAF MISSING A NAME is not kept.
	chain, key := leafOf(t, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), www)
	_, err = s.keepFor(t.Context(), held, chain, key, false)
	require.ErrorIs(t, err, cmclient.ErrUnfit)
	require.ErrorContains(t, err, "does not cover "+api)

	// ANOTHER PROJECT'S ORDER under a zone proven to be this one's is refused.
	_, err = forCertificate(c, ordered(otherID, api))
	require.ErrorIs(t, err, cmclient.ErrUnproven)
}

func TestAPairKeepsOnlyItsLatestOutcome(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	for range 5 {
		f.advance(time.Second)
		require.NoError(t, s.record(t.Context(), "a.test", projectID, outcomeProven))
	}
	var n int
	require.NoError(t, f.db.Reads().QueryRow(t.Context(), `SELECT count(*) FROM proofs WHERE zone = ? AND project = ?`, "a.test", projectID).Scan(&n))
	require.Equal(t, 1, n)

	f.advance(time.Second)
	require.NoError(t, s.record(t.Context(), "a.test", projectID, outcomeLost))
	_, ok, err := s.provenOwner(t.Context(), "a.test")
	require.NoError(t, err)
	require.False(t, ok, "the newest outcome stands")
}

// A newer domain key, minted later by any node, takes over: a cm node starting
// after it signs with it, and a claim signed with the older still proves.
func TestANewerDomainKeyTakesOver(t *testing.T) {
	f := newFleet(t, 1, false)
	d := f.domains(t)
	before, err := claimOf(t, d, projectID, customZone)
	require.NoError(t, err)
	f.publish(t, before)
	older, err := signing(t, f.nodes[0])
	require.NoError(t, err)

	key, err := NewDomainKey()
	require.NoError(t, err)
	later := fmt.Sprintf("%s/%020d-later", DomainSecret, time.Now().Add(time.Hour).UnixNano())
	require.NoError(t, rpctest.Sent(t, func() error { return f.nodes[0].secrets.Set(t.Context(), cloudKey, later, key) }))

	n := f.add(t)
	f.connect(t)
	newer, err := signing(t, n)
	require.NoError(t, err)
	require.NotEqual(t, older, newer, "a cm node starting later signs with the older key")
	require.NoError(t, proof(t, d, projectID, customZone), "a claim signed under the older key")
	after, err := claimOn(t, n, "other.test", projectID)
	require.NoError(t, err)
	f.publish(t, after)
	require.NoError(t, rpctest.Sent(t, func() error { return f.nodes[0].prove(t.Context(), projectID, "other.test") }),
		"a claim signed under the newer key")
}
