package cm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/samyfodil/musql/boost"
	"github.com/stretchr/testify/require"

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
	d, err := cmclient.NewDomains(f.host(t), fleetAt{f})
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	f.connect(t)
	return d
}

func (f *fleet) publish(t *testing.T, c *cmv1.DomainClaim) {
	t.Helper()
	require.Equal(t, "txt", c.GetType())
	f.txt.set(c.GetEntry(), c.GetToken())
}

func TestAClaimInTheTXTRecordProvesTheDomain(t *testing.T) {
	f := newFleet(t, 2, false)
	d := f.domains(t)

	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), cmclient.ErrUnproven, "nothing is claimed yet")

	c, err := d.Claim(t.Context(), projectID, "Shop.Test.")
	require.NoError(t, err)
	require.Equal(t, claimEntry(projectID, customZone), c.GetEntry())
	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), cmclient.ErrUnproven, "the record is not set")

	f.publish(t, c)
	require.NoError(t, d.Prove(t.Context(), projectID, customZone))
	require.ErrorIs(t, d.Prove(t.Context(), otherID, customZone), cmclient.ErrUnproven, "another project's record is at another name")
	f.txt.set(otherID[:8]+"."+customZone, c.GetToken())
	require.ErrorIs(t, d.Prove(t.Context(), otherID, customZone), cmclient.ErrUnproven, "a claim is for one project")
	require.ErrorIs(t, d.Prove(t.Context(), "not a cid", customZone), cmclient.ErrUnproven)

	// EVERY NODE SIGNS WITH THE CLOUD'S KEY: a claim signed by the second node
	// proves too, and there is one key to check it against.
	second, err := f.nodes[1].claim(t.Context(), "other.test", projectID)
	require.NoError(t, err)
	f.publish(t, second)
	require.NoError(t, d.Prove(t.Context(), projectID, "other.test"))
	keys, err := f.nodes[0].keys(t.Context())
	require.NoError(t, err)
	require.Len(t, keys, 1)
	_, mine, err := f.nodes[0].signingKey(t.Context())
	require.NoError(t, err)
	_, theirs, err := f.nodes[1].signingKey(t.Context())
	require.NoError(t, err)
	require.Equal(t, mine, theirs)

	// A CHILD NEEDS NO RECORD OF ITS OWN, and another project's is refused,
	// its own record or not.
	require.NoError(t, d.Prove(t.Context(), projectID, "eu."+customZone))
	require.NoError(t, d.Prove(t.Context(), projectID, "www.eu."+customZone))
	child, err := d.Claim(t.Context(), otherID, "eu."+customZone)
	require.NoError(t, err)
	f.publish(t, child)
	err = d.Prove(t.Context(), otherID, "eu."+customZone)
	require.ErrorIs(t, err, cmclient.ErrUnproven)
	require.ErrorContains(t, err, "is proven to be another project's")

	// THE RECORD GONE IS THE ZONE LOST, for the child too, and the next
	// owner's proof then takes it.
	f.txt.set(c.GetEntry(), "garbage")
	require.ErrorIs(t, d.Prove(t.Context(), projectID, "eu."+customZone), cmclient.ErrUnproven)
	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), cmclient.ErrUnproven)
	_, held, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, held)
	require.NoError(t, d.Prove(t.Context(), otherID, "eu."+customZone), "released, the child is the next owner's")

	f.txt.set(claimEntry(projectID, "garbage.test"), "garbage")
	require.ErrorIs(t, d.Prove(t.Context(), projectID, "garbage.test"), cmclient.ErrUnproven)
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
	_, err := d.Claim(t.Context(), "not a cid", customZone)
	require.ErrorIs(t, err, ErrBadClaim)
	_, err = d.Claim(t.Context(), projectID, "")
	require.ErrorIs(t, err, ErrBadClaim)

	_, err = cmclient.NewDomains(nil, at{})
	require.ErrorIs(t, err, cmclient.ErrNoHost)
	h := f.host(t)
	none, err := cmclient.NewDomains(h, at{})
	require.NoError(t, err)
	_, err = none.Claim(t.Context(), projectID, customZone)
	require.ErrorIs(t, err, cmclient.ErrNoPeers)
	require.ErrorIs(t, none.Prove(t.Context(), projectID, customZone), cmclient.ErrNoPeers)

	gone, err := cmclient.NewDomains(h, at{peers: []peer.ID{"nobody"}})
	require.NoError(t, err)
	_, err = gone.Claim(t.Context(), projectID, customZone)
	require.Error(t, err)
	require.ErrorIs(t, gone.Prove(t.Context(), projectID, customZone), cmclient.ErrUnproven)

	// A DATABASE THAT FAILS signs nothing and checks against nothing.
	on := cmOn(t, f.mn, f.ring)
	closed := database(t, on.Peer().Host(), nil)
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
	garbled, err := Open(fresh, database(t, fresh.Peer().Host(), nil), f.cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { garbled.Close() })
	require.NoError(t, garbled.secrets.Set(t.Context(), cloudKey, DomainSecret+"/00000000000000000001-bad", []byte("not a key")))
	_, err = garbled.claim(t.Context(), customZone, projectID)
	require.ErrorContains(t, err, "not PEM")
	other := cmOn(t, f.mn, f.ring)
	keyless, err := Open(other, database(t, other.Peer().Host(), nil), f.cfg, nil)
	require.NoError(t, err)
	t.Cleanup(func() { keyless.Close() })
	held, err := keyless.keys(t.Context())
	require.NoError(t, err)
	require.Empty(t, held)
	_, err = keyless.claim(t.Context(), customZone, projectID)
	require.NoError(t, err, "the first claim mints the cloud's domain key")
	held, err = keyless.keys(t.Context())
	require.NoError(t, err)
	require.Len(t, held, 1)

	local, err := cmclient.NewDomains(f.nodes[0].host, at{peers: []peer.ID{f.nodes[0].host.ID()}})
	require.NoError(t, err)
	_, err = local.Claim(t.Context(), projectID, customZone)
	require.NoError(t, err, "a cm node answers its own")
}

func TestACustomDomainIsCertifiedOnlyOnceProven(t *testing.T) {
	f := newFleet(t, 1, false)
	d := f.domains(t)
	name := "www." + customZone

	c := f.client(t)
	answer := c.Challenge
	f.http01.Store(&answer)

	_, err := c.ForProject(t.Context(), projectID, customZone, "www.elsewhere.test")
	require.ErrorIs(t, err, cmclient.ErrNotZone)
	_, err = c.ForProject(t.Context(), projectID, customZone, name)
	require.ErrorIs(t, err, cmclient.ErrUnproven)
	require.Zero(t, f.kept(t, name), "nothing is ordered for an unproven domain")

	claim, err := d.Claim(t.Context(), projectID, customZone)
	require.NoError(t, err)
	f.publish(t, claim)
	cert, err := c.ForProject(t.Context(), projectID, customZone, name)
	require.NoError(t, err)
	f.verify(t, cert, name)
	require.Equal(t, 1, f.kept(t, name))

	// A RENEWAL CHECKS AGAIN: the record gone, nothing is ordered and the
	// certificate held keeps answering until it expires.
	f.txt.set(claim.GetEntry(), "removed")
	owner := custom{project: projectID, zone: customZone}
	held, _, _, err := f.nodes[0].obtain(t.Context(), name, owner)
	require.NoError(t, err)
	f.advance(held.leaf.NotAfter.Sub(held.leaf.NotBefore) * 3 / 4)
	due, _, _, err := f.nodes[0].obtain(t.Context(), name, owner)
	require.NoError(t, err, "the held certificate answers")
	require.Equal(t, held.leaf.Raw, due.leaf.Raw)
	renewed(t, f.nodes[0])
	require.Equal(t, 1, f.kept(t, name), "nothing was ordered")
	_, proven, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, proven, "the loss is recorded")

	// A name in the cloud's own zone is the zone's, whatever is passed.
	inZone, err := c.ForProject(t.Context(), projectID, customZone, "a."+zone)
	require.NoError(t, err)
	f.verify(t, inZone, "a."+zone)

	// THE STORE KEEPS a chain for a name outside the cloud's zone only under its
	// zone, which it proved before it ordered.
	s := f.nodes[0]
	rec := &cmv1.Issued{Name: name, Chain: []byte("x"), Key: &cmv1.SecretRef{Name: "k"}}
	require.ErrorIs(t, keepErr(t, s, rec), cmclient.ErrNotZone)

	// ANOTHER PROJECT'S ORDER under a zone proven to be this one's is refused.
	_, err = c.ForProject(t.Context(), otherID, customZone, "api."+customZone)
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
	before, err := d.Claim(t.Context(), projectID, customZone)
	require.NoError(t, err)
	f.publish(t, before)
	_, older, err := f.nodes[0].signingKey(t.Context())
	require.NoError(t, err)

	key, err := NewDomainKey()
	require.NoError(t, err)
	later := fmt.Sprintf("%s/%020d-later", DomainSecret, time.Now().Add(time.Hour).UnixNano())
	require.NoError(t, f.nodes[0].secrets.Set(t.Context(), cloudKey, later, key))

	n := f.add(t)
	f.connect(t)
	_, newer, err := n.signingKey(t.Context())
	require.NoError(t, err)
	require.NotEqual(t, older, newer, "a cm node starting later signs with the older key")
	require.NoError(t, d.Prove(t.Context(), projectID, customZone), "a claim signed under the older key")
	after, err := n.claim(t.Context(), "other.test", projectID)
	require.NoError(t, err)
	f.publish(t, after)
	require.NoError(t, f.nodes[0].prove(t.Context(), projectID, "other.test"), "a claim signed under the newer key")
}
