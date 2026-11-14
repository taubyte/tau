package cm

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	cmv2 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v2"
	"github.com/taubyte/tau/pkg/secrets"
)

const (
	projectID  = "QmNTj7BY3YNySGaUrfuWjkomCME8fTcynvgHiNdX1hyLME"
	otherID    = "QmPZ9gcCEpqKTo6aq61g2nXGUhM4iCL3ewB6LDXZCtioEB"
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

func (f *fleet) domains(t *testing.T) *Domains {
	t.Helper()
	d, err := NewDomains(newHost(t, f.mn), fleetAt{f})
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })
	f.connect(t)
	return d
}

func (f *fleet) publish(t *testing.T, c *cmv2.DomainClaim) {
	t.Helper()
	require.Equal(t, "txt", c.GetType())
	f.txt.set(c.GetEntry(), c.GetToken())
}

func TestAClaimInTheTXTRecordProvesTheDomain(t *testing.T) {
	f := newFleet(t, 2, false)
	d := f.domains(t)

	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), ErrUnproven, "nothing is claimed yet")

	c, err := d.Claim(t.Context(), projectID, "Shop.Test.")
	require.NoError(t, err)
	require.Equal(t, projectID[:8]+"."+customZone, c.GetEntry())
	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), ErrUnproven, "the record is not set")

	f.publish(t, c)
	require.NoError(t, d.Prove(t.Context(), projectID, customZone))
	require.ErrorIs(t, d.Prove(t.Context(), otherID, customZone), ErrUnproven, "another project's record is at another name")
	f.txt.set(otherID[:8]+"."+customZone, c.GetToken())
	require.ErrorIs(t, d.Prove(t.Context(), otherID, customZone), ErrUnproven, "a claim is for one project")
	require.ErrorIs(t, d.Prove(t.Context(), "not a cid", customZone), ErrUnproven)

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
	require.ErrorIs(t, err, ErrUnproven)
	require.ErrorContains(t, err, "is proven to be another project's")

	// THE RECORD GONE IS THE ZONE LOST, for the child too, and the next
	// owner's proof then takes it.
	f.txt.set(c.GetEntry(), "garbage")
	require.ErrorIs(t, d.Prove(t.Context(), projectID, "eu."+customZone), ErrUnproven)
	require.ErrorIs(t, d.Prove(t.Context(), projectID, customZone), ErrUnproven)
	_, held, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, held)
	require.NoError(t, d.Prove(t.Context(), otherID, "eu."+customZone), "released, the child is the next owner's")

	f.txt.set(projectID[:8]+".garbage.test", "garbage")
	require.ErrorIs(t, d.Prove(t.Context(), projectID, "garbage.test"), ErrUnproven)
}

func TestTheFirstProofOfAZoneOwnsIt(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	put := func(zone, project, at, outcome string) {
		require.NoError(t, f.db.Put(t.Context(), domainProvenPrefix+zone+"/"+project+"/"+at, []byte(outcome)))
	}
	owner := func(zone string) (string, bool) {
		o, ok, err := s.provenOwner(t.Context(), zone)
		require.NoError(t, err)
		return o, ok
	}
	put("a.test", otherID, "00000000000000000002", outcomeProven)
	put("a.test", projectID, "00000000000000000001", outcomeProven)
	o, ok := owner("a.test")
	require.True(t, ok)
	require.Equal(t, projectID, o)

	// THE LATEST OUTCOME PER PROJECT STANDS: lost, the other one owns it.
	put("a.test", projectID, "00000000000000000003", outcomeLost)
	o, _ = owner("a.test")
	require.Equal(t, otherID, o)
	put("a.test", projectID, "00000000000000000000", outcomeProven)
	o, _ = owner("a.test")
	require.Equal(t, otherID, o, "an older outcome replicated late changes nothing")

	put("b.test", otherID, "00000000000000000001", outcomeProven)
	put("b.test", projectID, "00000000000000000001", outcomeProven)
	o, _ = owner("b.test")
	require.Equal(t, min(projectID, otherID), o)

	put("c.test", projectID, "00000000000000000001", outcomeLost)
	_, ok = owner("c.test")
	require.False(t, ok)
	require.Equal(t, []string{"test.example", "a.test.example"}, ancestors("a.test.example")[0:2])
	require.ErrorIs(t, s.prove(t.Context(), "not a cid", "a.test"), ErrUnproven)
}

func TestWhatAClaimRefuses(t *testing.T) {
	f := newFleet(t, 1, false)
	d := f.domains(t)
	_, err := d.Claim(t.Context(), "not a cid", customZone)
	require.ErrorIs(t, err, ErrBadClaim)
	_, err = d.Claim(t.Context(), projectID, "")
	require.ErrorIs(t, err, ErrBadClaim)

	_, err = NewDomains(nil, at{})
	require.ErrorIs(t, err, ErrNoHost)
	h := newHost(t, f.mn)
	none, err := NewDomains(h, at{})
	require.NoError(t, err)
	_, err = none.Claim(t.Context(), projectID, customZone)
	require.ErrorIs(t, err, ErrNoMembers)
	require.ErrorIs(t, none.Prove(t.Context(), projectID, customZone), ErrNoMembers)

	gone, err := NewDomains(h, at{members: []peer.ID{"nobody"}})
	require.NoError(t, err)
	_, err = gone.Claim(t.Context(), projectID, customZone)
	require.Error(t, err)
	require.ErrorIs(t, gone.Prove(t.Context(), projectID, customZone), ErrUnproven)

	// A STORE WHOSE SECRETS CANNOT BE READ signs nothing and checks against nothing.
	db, err := kvdbmock.New().New(nil, "d", 0)
	require.NoError(t, err)
	failing, err := secrets.New(f.keyring, failingStore{}, Name)
	require.NoError(t, err)
	t.Cleanup(func() { failing.Close() })
	broken, err := Open(h, db, f.cfg, failing, nil)
	require.NoError(t, err)
	t.Cleanup(func() { broken.Close() })
	_, err = broken.claim(t.Context(), customZone, projectID)
	require.ErrorContains(t, err, "down")
	_, err = broken.keys(t.Context())
	require.ErrorContains(t, err, "down")

	// A KEPT VERSION THAT IS NOT A KEY is refused, not signed past; and a cloud with
	// no key kept yet has nothing to check a claim against until one is minted.
	fresh, err := kvdbmock.New().New(nil, "fresh", 0)
	require.NoError(t, err)
	f.sealedDB = fresh
	garbledSecrets := f.sealer(t)
	require.NoError(t, garbledSecrets.Set(t.Context(), cloudKey, DomainSecret+"/00000000000000000001-bad", []byte("not a key")))
	garbled, err := Open(h, db, f.cfg, garbledSecrets, nil)
	require.NoError(t, err)
	t.Cleanup(func() { garbled.Close() })
	_, err = garbled.claim(t.Context(), customZone, projectID)
	require.ErrorContains(t, err, "not PEM")
	other, err := kvdbmock.New().New(nil, "other", 0)
	require.NoError(t, err)
	f.sealedDB = other
	keyless, err := Open(h, db, f.cfg, f.sealer(t), nil)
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

	local, err := NewDomains(h, at{local: f.nodes[0]})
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
	require.ErrorIs(t, err, ErrNotZone)
	_, err = c.ForProject(t.Context(), projectID, customZone, name)
	require.ErrorIs(t, err, ErrUnproven)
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
	c.mu.Lock()
	cached := c.cache[name]
	c.mu.Unlock()
	f.advance(cached.cert.Leaf.NotAfter.Sub(cached.cert.Leaf.NotBefore) * 3 / 4)
	_, err = c.obtain(t.Context(), name, custom{project: projectID, zone: customZone})
	require.NoError(t, err, "the held certificate answers")
	require.Equal(t, 1, f.kept(t, name), "nothing was ordered")
	_, held, err := f.nodes[0].provenOwner(t.Context(), customZone)
	require.NoError(t, err)
	require.False(t, held, "the loss is recorded")

	// A name in the cloud's own zone is the zone's, whatever is passed.
	inZone, err := c.ForProject(t.Context(), projectID, customZone, "a."+zone)
	require.NoError(t, err)
	f.verify(t, inZone, "a."+zone)

	// THE STORE KEEPS a chain for a name outside the cloud's zone only under its
	// zone, which it proved before it ordered.
	s := f.nodes[0]
	rec := &cmv2.Issued{Name: name, Chain: []byte("x"), Key: &cmv2.SecretRef{Name: "k"}}
	require.ErrorIs(t, s.keep(t.Context(), rec), ErrNotZone)

	// ANOTHER PROJECT'S ORDER under a zone proven to be this one's is refused.
	_, err = c.ForProject(t.Context(), otherID, customZone, "api."+customZone)
	require.ErrorIs(t, err, ErrUnproven)
}

func TestAPairKeepsOnlyItsLatestOutcome(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	prefix := domainProvenPrefix + "a.test/" + projectID + "/"
	for range 5 {
		f.advance(time.Second)
		require.NoError(t, s.record(t.Context(), "a.test", projectID, outcomeProven))
	}
	keys, err := f.db.List(t.Context(), prefix)
	require.NoError(t, err)
	require.Len(t, keys, 1)

	ahead := fmt.Sprintf("%s%020d", prefix, f.clock().Add(time.Hour).UnixNano())
	require.NoError(t, f.db.Put(t.Context(), ahead, []byte(outcomeLost)))
	f.advance(time.Second)
	require.NoError(t, s.record(t.Context(), "a.test", projectID, outcomeProven))
	keys, err = f.db.List(t.Context(), prefix)
	require.NoError(t, err)
	require.Equal(t, []string{ahead}, keys)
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
	require.NoError(t, f.sealed[0].Set(t.Context(), cloudKey, later, key))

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
