package cm

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	mdns "github.com/miekg/dns"
	"github.com/samyfodil/musql/boost"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/stretchr/testify/assert"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	"github.com/taubyte/tau/pkg/secrets"
	cmclient "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/keyring"
)

const zone = "tau.example.io"

// The CA is pebble, in process. Its resolver answers `_acme-challenge` TXT
// lookups from a copy of the challenge store, which is exactly what a dns
// node does, and A lookups outside the zone from loopback, where a server
// answers HTTP-01 for a custom domain's name.

type fleet struct {
	mn *taupeer.Mocknet
	// ring runs the keyring cm nodes find by discovery; hosts are every other node
	// of the test, which a cm node started later is connected to.
	ring    *servicetest.Instance
	cms     []*servicetest.Instance
	hosts   []host.Host
	db      *raftsql.Database
	cfg     cmclient.Config
	chStore *pkgcache.MemStore
	nodes   []*Store
	ca      *ca.CAImpl
	pebble  *httptest.Server
	txt     *records
	http01  atomic.Pointer[func(string) (string, bool)]
	now     time.Time
	nowMu   sync.Mutex
	nodesMu sync.Mutex
}

func (f *fleet) clock() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *fleet) advance(d time.Duration) {
	f.nowMu.Lock()
	f.now = f.now.Add(d)
	f.nowMu.Unlock()
}

// at is cm found where a test says: these peers.
type at struct{ peers []peer.ID }

func (a at) Peers() []peer.ID { return a.peers }

// fleetAt is the fleet's cm nodes, as they are when asked.
type fleetAt struct{ f *fleet }

func (a fleetAt) Peers() []peer.ID { return a.f.peers() }

func (f *fleet) peers() []peer.ID {
	f.nodesMu.Lock()
	defer f.nodesMu.Unlock()
	var out []peer.ID
	for _, n := range f.nodes {
		out = append(out, n.host.ID())
	}
	return out
}

// host is a node of the test that runs no cm, connected to every cm node.
func (f *fleet) host(t *testing.T) host.Host {
	t.Helper()
	f.nodesMu.Lock()
	cms := slices.Clone(f.cms)
	f.nodesMu.Unlock()
	h := servicetest.New(t, f.mn, cms...).Host()
	f.nodesMu.Lock()
	f.hosts = append(f.hosts, h)
	f.nodesMu.Unlock()
	return h
}

func (f *fleet) challenges(t *testing.T) *cmclient.Challenges {
	t.Helper()
	c, err := cmclient.ChallengesIn(t.Context(), f.chStore, f.clock)
	require.NoError(t, err)
	return c
}

// keyringOn runs a keyring of one node on mn, and waits until it has made the ring
// cm's keys are stored in.
func keyringOn(t *testing.T, mn *taupeer.Mocknet) *servicetest.Instance {
	t.Helper()
	ring := servicetest.New(t, mn)
	k, err := keyring.New(ring.For(t, keyring.Descriptor.Name))
	require.NoError(t, err)
	ring.Start(t, keyring.Descriptor.Name, k)
	nodes := secrets.OnHost(servicetest.As(ring, "test"))
	t.Cleanup(func() { nodes.Close() })
	require.Eventually(t, func() bool {
		api, err := nodes.At(ring.ID())
		if err != nil {
			return false
		}
		res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
		return err == nil && slices.ContainsFunc(res.Msg.GetRings(), func(r *keyringv1.Ring) bool { return !r.GetGenesis() })
	}, 30*time.Second, 20*time.Millisecond, "the keyring never made a ring")
	return ring
}

// cmOn is a cm node's instance on mn, finding the keyring by discovery.
func cmOn(t *testing.T, mn *taupeer.Mocknet, ring *servicetest.Instance, others ...*servicetest.Instance) service.Host {
	t.Helper()
	return servicetest.As(servicetest.New(t, mn, append([]*servicetest.Instance{ring}, others...)...), Name)
}

// newFleet starts pebble and n cm nodes over one database, which is what replication
// converges them to, the first leading it, and a keyring.
func newFleet(t *testing.T, n int, wildcard bool) *fleet {
	t.Helper()
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	t.Setenv("PEBBLE_AUTHZREUSE", "0")
	mn := peertest.Net(t)
	f := &fleet{mn: mn, ring: keyringOn(t, mn), now: time.Now(), chStore: pkgcache.NewMemStore(), txt: &records{m: map[string][]string{}}}
	f.db = database(t, f.ring.Host(), replicated{f})

	logger := log.New(io.Discard, "", 0)
	store := db.NewMemoryStore()
	f.ca = ca.New(logger, store, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})

	reader := f.challenges(t)
	reader.Wait(0)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	answers := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		name := strings.TrimSuffix(q.Name, ".")
		if q.Qtype == mdns.TypeA && !cmclient.Under(zone, name) {
			m.Answer = append(m.Answer, &mdns.A{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeA, Class: mdns.ClassINET}, A: net.IPv4(127, 0, 0, 1)})
		}
		if values, err := f.txt.LookupTXT(context.Background(), name); err == nil && q.Qtype == mdns.TypeTXT {
			for _, v := range values {
				m.Answer = append(m.Answer, &mdns.TXT{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeTXT, Class: mdns.ClassINET}, Txt: []string{v}})
			}
		}
		if fqdn, ok := strings.CutPrefix(strings.TrimSuffix(q.Name, "."), "_acme-challenge."); ok && q.Qtype == mdns.TypeTXT {
			values, _ := reader.Challenges(context.Background(), fqdn)
			for _, v := range values {
				m.Answer = append(m.Answer, &mdns.TXT{Hdr: mdns.RR_Header{Name: q.Name, Rrtype: mdns.TypeTXT, Class: mdns.ClassINET, Ttl: 0}, Txt: []string{v}})
			}
		}
		w.WriteMsg(m)
	})
	srv := &mdns.Server{Listener: l, Handler: answers}
	go srv.ActivateAndServe()
	t.Cleanup(func() { srv.Shutdown() })
	// THE SAME ANSWERS OVER UDP on the same port, which a resolver asks first: cm
	// looks a domain's claim up through the resolver its config names.
	pc, err := net.ListenPacket("udp", l.Addr().String())
	require.NoError(t, err)
	udp := &mdns.Server{PacketConn: pc, Handler: answers}
	go udp.ActivateAndServe()
	t.Cleanup(func() { udp.Shutdown() })

	challenge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := f.http01.Load()
		token, ok := strings.CutPrefix(r.URL.Path, "/.well-known/acme-challenge/")
		if answer == nil || !ok {
			http.NotFound(w, r)
			return
		}
		if a, ok := (*answer)(token); ok {
			io.WriteString(w, a)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(challenge.Close)
	v := va.New(logger, challenge.Listener.Addr().(*net.TCPAddr).Port, 0, false, l.Addr().String(), store)
	front := wfe.New(logger, store, v, f.ca, nil, false, false, 0, 0)
	f.pebble = httptest.NewTLSServer(front.Handler())
	t.Cleanup(f.pebble.Close)

	f.cfg = cmclient.Config{Certificate: cmclient.CertificateConfig{
		ACME: pkgcertificate.ACME{
			Enabled:   true,
			Directory: f.pebble.URL + "/dir",
			RootCA:    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.pebble.Certificate().Raw})),
		},
		Wildcard: wildcard,
		Zone:     zone + ".",
	}, Resolver: l.Addr().String()}
	for range n {
		f.add(t)
	}
	f.connect(t)
	return f
}

// add starts one more cm node over the fleet's database, its secrets sealed under
// the fleet's keyring, which it finds by discovery. The first leads the database;
// each after follows it.
func (f *fleet) add(t *testing.T) *Store {
	t.Helper()
	f.nodesMu.Lock()
	cms := slices.Clone(f.cms)
	f.nodesMu.Unlock()
	in := servicetest.New(t, f.mn, append([]*servicetest.Instance{f.ring}, cms...)...)
	s, err := Open(servicetest.As(in, Name), f.db, f.cfg, f.challenges(t), WithClock(f.clock), WithStoreLogger(t.Logf))
	require.NoError(t, err)
	if len(cms) > 0 {
		s.group = following{Cluster: f.db.Group(), leader: cms[0].ID()}
	}
	require.NoError(t, s.Start(t.Context()))
	t.Cleanup(func() { s.Close() })
	f.nodesMu.Lock()
	f.cms = append(f.cms, in)
	f.nodes = append(f.nodes, s)
	f.nodesMu.Unlock()
	f.connect(t)
	return s
}

// client is a node that is not a cm node: it reaches the fleet's.
func (f *fleet) client(t *testing.T, opts ...cmclient.ClientOption) *cmclient.Client {
	t.Helper()
	c, err := cmclient.NewClient(f.host(t), fleetAt{f}, f.cfg, append([]cmclient.ClientOption{cmclient.WithLogger(t.Logf)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// connect connects every node of the test to every cm node, so one started after a
// client is reached by it too.
func (f *fleet) connect(t *testing.T) {
	t.Helper()
	require.NoError(t, f.mn.LinkAll())
	f.nodesMu.Lock()
	defer f.nodesMu.Unlock()
	for _, cm := range f.cms {
		for _, h := range f.hosts {
			require.NoError(t, h.Connect(t.Context(), cm.Host().Peerstore().PeerInfo(cm.ID())))
		}
	}
}

func (f *fleet) verify(t *testing.T, cert tls.Certificate, name string) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(f.ca.GetRootCert(0).PEM())
	inter := x509.NewCertPool()
	inter.AppendCertsFromPEM(f.ca.GetIntermediateCert(0).PEM())
	_, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: roots, Intermediates: inter})
	require.NoError(t, err)
}

// replicated is the fleet's database's changes as replication would make them: every
// commit is heard by every node's store, as each node's own database would.
type replicated struct{ f *fleet }

func (c replicated) Changed(key string) {
	for _, s := range c.f.stores() {
		s.Changed(key)
	}
}

func (c replicated) Reset() {
	for _, s := range c.f.stores() {
		s.Reset()
	}
}

// following is a member of cm's group that another leads.
type following struct {
	raft.Cluster
	leader peer.ID
}

func (following) IsLeader() bool             { return false }
func (f following) Leader() (peer.ID, error) { return f.leader, nil }

// database is a cm database on a group of one, which leads it.
func database(t *testing.T, h host.Host, changes raftsql.Changes) *raftsql.Database {
	t.Helper()
	db, err := raftsql.Open(t.Context(), raftsql.Config{Root: t.TempDir(), Name: Name, Protocol: Protocol, Groups: raft.MockGroups{}, Host: h, Peers: service.NewServed(h, nil, rpc.Retry{}), Changes: changes})
	require.NoError(t, err)
	t.Cleanup(func() { db.Close() })
	return db
}

func (f *fleet) stores() []*Store {
	f.nodesMu.Lock()
	defer f.nodesMu.Unlock()
	return slices.Clone(f.nodes)
}

// renewed waits for every renewal s ordered behind a certificate to end.
func renewed(t *testing.T, s *Store) {
	t.Helper()
	require.Eventually(t, func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.renewing) == 0
	}, 30*time.Second, 20*time.Millisecond, "a renewal never ended")
}

func (f *fleet) kept(t *testing.T, name string) int {
	t.Helper()
	if ok, err := f.nodes[0].ready(t.Context()); err != nil || !ok {
		require.NoError(t, err)
		return 0
	}
	var n int
	require.NoError(t, f.db.Reads().QueryRow(t.Context(), `SELECT count(*) FROM certificates WHERE name = ?`, name).Scan(&n))
	return n
}

func TestCmOrdersWhatANodeAsksForAndHandsEveryNodeTheSame(t *testing.T) {
	f := newFleet(t, 2, false)
	c := f.client(t)

	for _, name := range []string{"build.tau.example.io", "api.shop.tau.example.io"} {
		cert, err := c.GetCertificate(&tls.ClientHelloInfo{ServerName: strings.ToUpper(name) + "."})
		require.NoError(t, err, name)
		f.verify(t, *cert, name)

		// ANOTHER NODE IS HANDED THE SAME ONE: cm orders once.
		again, err := f.client(t).Certificate(t.Context(), name)
		require.NoError(t, err)
		require.Equal(t, cert.Certificate[0], again.Certificate[0])
		require.Equal(t, 1, f.kept(t, name))
	}

	// THE KEYS ARE CM'S, sealed: one per issuance, none in the clear.
	leaves, err := f.nodes[0].secrets.List(t.Context(), leafPrefix)
	require.NoError(t, err)
	require.Len(t, leaves, 2)
	rows, err := f.db.Reads().Query(t.Context(), `SELECT ciphertext FROM sealed`)
	require.NoError(t, err)
	var v []byte
	for rows.Next(&v) {
		require.NotContains(t, string(v), "PRIVATE KEY", "a key was kept in the clear")
	}
	rows.Close()
	require.NoError(t, rows.Err())

	// ONE ACCOUNT, minted by cm, and HTTP-01 answered by any node from its
	// thumbprint.
	a, ok := c.Challenge("tok")
	require.True(t, ok)
	b, ok := f.client(t).Challenge("tok")
	require.True(t, ok)
	require.Equal(t, a, b)
	require.True(t, strings.HasPrefix(a, "tok."))
	_, ok = c.Challenge("not/a/token")
	require.False(t, ok)
	accounts, err := f.nodes[1].secrets.List(t.Context(), AccountSecret+"/")
	require.NoError(t, err)
	require.Len(t, accounts, 1)

	// NO TXT RECORD OUTLIVES ITS CHALLENGE.
	left := f.challenges(t)
	left.Wait(50 * time.Millisecond)
	_, err = left.Challenges(t.Context(), "build.tau.example.io")
	require.ErrorIs(t, err, cmclient.ErrNoValue)

	// A NAME OUTSIDE THE ZONE is refused before any node is asked.
	_, err = c.Certificate(t.Context(), "shop.example.com")
	require.ErrorIs(t, err, cmclient.ErrNotZone)
	_, err = c.GetCertificate(&tls.ClientHelloInfo{})
	require.Error(t, err)
}

func TestTheWildcardAnswersEveryServiceName(t *testing.T) {
	f := newFleet(t, 1, true)
	c := f.client(t)

	cert, err := c.Certificate(t.Context(), "dns.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, []string{"*.tau.example.io"}, cert.Leaf.DNSNames)
	f.verify(t, cert, "dns.tau.example.io")

	other, err := c.Certificate(t.Context(), "build.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, cert.Certificate[0], other.Certificate[0], "the one wildcard, not a second issuance")

	generated, err := c.Certificate(t.Context(), "api.shop.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, []string{"api.shop.tau.example.io"}, generated.Leaf.DNSNames)
}

func TestNodesAskingOneCmNodeAtOnceGetOneIssuance(t *testing.T) {
	f := newFleet(t, 1, false)
	const name = "w." + zone
	var wg sync.WaitGroup
	certs := make([]tls.Certificate, 4)
	for i := range certs {
		c := f.client(t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			cert, err := c.Certificate(context.Background(), name)
			assert.NoError(t, err)
			certs[i] = cert
		}()
	}
	wg.Wait()
	for _, cert := range certs[1:] {
		require.Equal(t, certs[0].Certificate[0], cert.Certificate[0])
	}
	require.Equal(t, 1, f.kept(t, name), "one cm node ordered one name twice")
}

func TestANodeHoldingACertificateIsToldOfANewerOne(t *testing.T) {
	f := newFleet(t, 2, false)
	const name = "dup." + zone
	a := f.client(t)
	require.Eventually(t, func() bool { return a.Sessions() == 2 }, 30*time.Second, 20*time.Millisecond, "the client never held a session on each cm node")
	_, err := a.Certificate(t.Context(), name)
	require.NoError(t, err)

	// THE LEADER ORDERS ANOTHER, as a renewal does.
	ordered, err := f.nodes[0].ordered(name, custom{})
	require.NoError(t, err)
	require.Equal(t, 2, f.kept(t, name))
	newest, _, err := f.nodes[0].newestWithKey(t.Context(), name, &protocolcache.Depends{})
	require.NoError(t, err)
	require.Equal(t, ordered.leaf.Raw, newest.leaf.Raw)

	// A NODE CACHING ONE is told of the newer issuance, and reads it.
	require.Eventually(t, func() bool {
		got, err := a.Certificate(t.Context(), name)
		return err == nil && slices.Equal(got.Certificate[0], newest.leaf.Raw)
	}, 10*time.Second, 20*time.Millisecond, "a node holding a certificate was never told of a newer one")
}

// An issuance's key is kept before its chain, so one whose key is gone lost it: it
// is passed over, and a read depends on the name's issuances.
func TestAnIssuanceWhoseKeyIsGoneIsPassedOver(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	const name = "two-step." + zone
	first, _, _, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err)

	gone := proto.Clone(first.record).(*cmv1.Issued)
	gone.Key = &cmv1.SecretRef{Name: leafPrefix + "gone"}
	require.NoError(t, s.keep(t.Context(), gone))
	got, _, d, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err)
	require.Equal(t, first.record.GetKey().GetName(), got.record.GetKey().GetName(), "an issuance whose key is gone was handed out")
	require.True(t, d.Covers(certificateKey(name, "x")), "a read depends on the name's issuances")
}

// A cm node that does not lead cm's database orders nothing: the one that does
// orders what it is asked for, and the answer is handed on. Its secrets are written
// by the leader too, whichever node sets them.
func TestAFollowerHandsWhatItWritesToTheLeader(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.nodes[1]
	const name = "followed." + zone

	_, _, _, err := follower.obtain(t.Context(), name, custom{})
	require.ErrorIs(t, err, errElsewhere, "a follower ordered")
	res, err := handler{follower}.Obtain(t.Context(), connect.NewRequest(&cmv1.ObtainRequest{Name: name}))
	require.NoError(t, err)
	require.Equal(t, 1, f.kept(t, name))
	held, err := leader.newest(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, held.record.GetKey().GetName(), res.Msg.GetIssuance(), "the leader's issuance is handed on")
	again, err := handler{follower}.Obtain(t.Context(), connect.NewRequest(&cmv1.ObtainRequest{Name: name}))
	require.NoError(t, err)
	require.Equal(t, res.Msg.GetIssuance(), again.Msg.GetIssuance(), "kept, a follower answers itself")

	require.NoError(t, follower.secrets.Set(t.Context(), leafKey, leafPrefix+"set-by-a-follower", []byte("k")))
	got, err := leader.secrets.Get(t.Context(), leafPrefix+"set-by-a-follower")
	require.NoError(t, err)
	require.Equal(t, "k", string(got))
	require.NoError(t, follower.secrets.Delete(t.Context(), leafPrefix+"set-by-a-follower"))
	_, err = leader.secrets.Get(t.Context(), leafPrefix+"set-by-a-follower")
	require.ErrorIs(t, err, secrets.ErrNotFound)

	// A REQUEST ALREADY SENT ON is not sent again: the leadership is moving.
	moved := sent(&cmv1.ObtainRequest{Name: "moved." + zone})
	_, err = handler{follower}.Obtain(t.Context(), moved)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorContains(t, err, errMoving.Error())
	_, err = sealedHandler{follower}.Put(t.Context(), sent(&cmv1.SealedPut{Name: "x", Sealed: &keyringv1.Sealed{}}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a follower wrote a sealed secret handed to it")

	// A FOLLOWER WHOSE LEADER IS UNKNOWN writes nothing.
	lost := &Store{host: follower.host, group: lostLeader{f.db.Group()}}
	_, err = lost.leader(nil)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
}

// lostLeader is a member of a group with no leader it knows of.
type lostLeader struct{ raft.Cluster }

func (lostLeader) IsLeader() bool           { return false }
func (lostLeader) Leader() (peer.ID, error) { return "", errDown }

// A due certificate a follower holds is renewed by the leader, which the follower
// asks to.
func TestAFollowerHoldingADueCertificateHasTheLeaderRenewIt(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.nodes[1]
	const name = "due." + zone
	first, _, _, err := leader.obtain(t.Context(), name, custom{})
	require.NoError(t, err)
	f.advance(first.leaf.NotAfter.Sub(first.leaf.NotBefore) * 3 / 4)
	due, _, _, err := follower.obtain(t.Context(), name, custom{})
	require.NoError(t, err, "the held certificate answers")
	require.Equal(t, first.leaf.Raw, due.leaf.Raw)
	require.Eventually(t, func() bool { return f.kept(t, name) == 2 }, 30*time.Second, 50*time.Millisecond, "the leader never renewed it")
	renewed(t, follower)
	renewed(t, leader)
}

// The certificate a node is handed is cached, bound to the name's issuances, so the
// order that made it tells the session nothing; a write under them drops it.
func TestAHandedCertificateIsCachedUntilAChange(t *testing.T) {
	f := newFleet(t, 1, false)
	const name = "told." + zone
	c := f.client(t)
	require.Eventually(t, func() bool { return c.Sessions() == 1 }, 30*time.Second, 20*time.Millisecond, "the client never held a session")
	_, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, 1, c.Cached(), "the answer to the order was not cached")
	require.Equal(t, []string{name}, c.Held(), "a gateway holding it does not say so")

	f.nodes[0].Changed(certificateKey(name, "x"))
	require.Eventually(t, func() bool { return c.Cached() == 0 }, 10*time.Second, 20*time.Millisecond,
		"a change kept the certificate it makes stale")
}

// A reader's sessions are cm's own: released on its own protocol, fed by its own
// database's changes, which reach the store once there is one.
func TestCmsSessionsAreItsOwn(t *testing.T) {
	f := newFleet(t, 1, false)
	reader := f.host(t)
	conn, err := rpc.NewClient(reader, f.nodes[0].host.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	svc := cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = svc.Forget(t.Context(), connect.NewRequest(&protocolcachev1.ForgetRequest{Session: "gone", Entries: []uint64{1}}))
	require.NoError(t, err, "releasing on a session that is gone is nothing")
	lone, err := cmclient.NewClient(reader, at{}, f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { lone.Close() })
	_, err = lone.Certificate(t.Context(), "x."+zone)
	require.ErrorIs(t, err, cmclient.ErrNoPeers)

	var h heard
	h.Changed(certificateKey("x", "1"))
	h.Reset()
	h.store.Store(f.nodes[0])
	h.Changed(certificateKey("x", "1"))
	h.Reset()

	_, err = keeper{f.nodes[0]}.Load(t.Context(), "x")
	require.ErrorIs(t, err, acme.ErrMiss, "the store decides what to order itself")
}

func TestADueCertificateIsRenewedAndAnOutageKeepsTheOldOne(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	// A CLIENT ON THE CM NODE ITSELF calls it over the route the node keeps to itself.
	c, err := cmclient.NewClient(s.host, at{peers: []peer.ID{s.host.ID()}}, f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	const name = "r." + zone

	first, err := c.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: name})
	require.NoError(t, err)

	// DUE: the held one answers while cm orders its successor.
	f.advance(first.Leaf.NotAfter.Sub(first.Leaf.NotBefore) * 3 / 4)
	again, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, first.Certificate[0], again.Certificate[0])
	require.Eventually(t, func() bool {
		got, err := c.Certificate(t.Context(), name)
		return err == nil && !got.Leaf.Equal(first.Leaf)
	}, 30*time.Second, 50*time.Millisecond, "the renewed certificate replaces it")

	// THE CA GONE, a due certificate is still handed out. pebble dates what it
	// issues by the real clock, so the renewed one is due by the advanced clock.
	f.pebble.Close()
	renewed(t, s)
	held, err := s.newest(t.Context(), name)
	require.NoError(t, err)
	got, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, held.leaf.Raw, got.Certificate[0])
	renewed(t, s)

	// AND A NAME NOTHING IS KEPT FOR is an error, not a wrong certificate.
	_, err = c.Certificate(t.Context(), "never."+zone)
	require.Error(t, err)
}

func TestWhatIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	h := cmOn(t, mn, keyringOn(t, mn))
	db := database(t, h.Peer().Host(), nil)
	cfg := func(c cmclient.CertificateConfig) cmclient.Config { return cmclient.Config{Certificate: c} }
	acmeOn := pkgcertificate.ACME{Enabled: true}
	on := cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone})

	_, err := Open(nil, db, on, nil)
	require.ErrorIs(t, err, cmclient.ErrNoHost)
	_, err = Open(h, nil, on, nil)
	require.ErrorIs(t, err, ErrNoDB)
	open := func(c cmclient.Config) (*Store, error) {
		s, err := Open(h, db, c, nil)
		if err == nil {
			t.Cleanup(func() { s.Close() })
		}
		return s, err
	}
	_, err = open(cfg(cmclient.CertificateConfig{Zone: zone}))
	require.NoError(t, err, "a cloud that issues nothing still proves its domains")
	_, err = open(cfg(cmclient.CertificateConfig{}))
	require.ErrorIs(t, err, cmclient.ErrNoZone)
	_, err = open(cfg(cmclient.CertificateConfig{ACME: acmeOn}))
	require.ErrorIs(t, err, cmclient.ErrNoZone)
	_, err = open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: "tls-alpn-01"}))
	require.ErrorContains(t, err, "neither")
	_, err = open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: cmclient.ChallengeHTTP, Wildcard: true}))
	require.ErrorContains(t, err, "dns-01 only")

	// A CLOUD THAT ISSUES NOTHING orders nothing and has no account to answer from.
	quiet, err := open(cfg(cmclient.CertificateConfig{Zone: zone}))
	require.NoError(t, err)
	_, _, _, err = quiet.obtain(t.Context(), "a."+zone, custom{})
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	_, err = quiet.thumbprint(t.Context())
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	require.ErrorIs(t, cmclient.Unwire(wire(cmclient.ErrDisabled)), cmclient.ErrDisabled)
	require.ErrorIs(t, cmclient.Unwire(wire(cmclient.ErrUnproven)), cmclient.ErrUnproven)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(errors.New("x"))))

	// DNS-01 WITHOUT A STORE to present in is refused; HTTP-01 needs none.
	dns, err := open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: cmclient.ChallengeDNS}))
	require.NoError(t, err)
	_, err = dns.acmeIssuer(t.Context())
	require.ErrorIs(t, err, cmclient.ErrNoChallenges)
	http01, err := open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: cmclient.ChallengeHTTP}))
	require.NoError(t, err)
	_, err = http01.acmeIssuer(t.Context())
	require.NoError(t, err)

	// WHAT AN ISSUER HANDS OVER is kept only whole, its key first: a key that cannot
	// be kept keeps no chain, and a chain that cannot be kept takes its key back out.
	require.ErrorContains(t, keeper{http01}.Keep(t.Context(), "a."+zone, []byte("no pem")), "no chain")
	keyless, err := Open(h, database(t, h.Peer().Host(), nil), on, nil)
	require.NoError(t, err)
	t.Cleanup(func() { keyless.Close() })
	keyless.group = lostLeader{keyless.group}
	require.ErrorContains(t, keeper{keyless}.Keep(t.Context(), "a."+zone, pemOf(t)), "keeping the key")
	_, err = keyless.newest(t.Context(), "a."+zone)
	require.ErrorIs(t, err, ErrNotKept, "a chain was kept without its key")
	require.ErrorContains(t, keeper{http01}.Keep(t.Context(), "b."+zone, pemOf(t)), "does not name it")
	leaves, err := http01.secrets.List(t.Context(), leafPrefix)
	require.NoError(t, err)
	require.Empty(t, leaves, "a chain that was not kept left its key")
	require.NoError(t, keeper{http01}.Keep(t.Context(), "a."+zone, pemOf(t)))

	// CLIENTS.
	none := at{}
	_, err = cmclient.NewClient(nil, none, on)
	require.ErrorIs(t, err, cmclient.ErrNoHost)
	_, err = cmclient.NewClient(h.Peer().Host(), none, cfg(cmclient.CertificateConfig{ACME: acmeOn}))
	require.ErrorIs(t, err, cmclient.ErrNoZone)
	c, err := cmclient.NewClient(h.Peer().Host(), none, on)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	_, ok := c.Challenge("tok")
	require.False(t, ok, "a client reaching no cm node answers no challenge")
	_, err = c.Certificate(t.Context(), "a."+zone)
	require.ErrorIs(t, err, cmclient.ErrNoPeers)
}

var errDown = errors.New("down")

// keepErr is what keep answers rec with.
func keepErr(t *testing.T, s *Store, rec *cmv1.Issued) error {
	t.Helper()
	return s.keep(t.Context(), rec)
}

// row writes one issuance as it would be kept, whatever its chain.
func row(t *testing.T, s *Store, name, secret string, notAfter time.Time, chain string) {
	t.Helper()
	require.NoError(t, s.commit(t.Context(), func(tx *boost.Tx) ([]string, error) {
		_, err := tx.Exec(t.Context(), `INSERT INTO certificates (name, secret, not_after, chain, project, zone, kept_at) VALUES (?, ?, ?, ?, '', '', 0)`,
			name, secret, notAfter.Unix(), chain)
		return nil, err
	}))
}

// pemOf is a self-signed chain and its key, as an issuer hands a store.
func pemOf(t *testing.T) []byte {
	t.Helper()
	key, keyPEM, err := acme.MintKey()
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"a." + zone}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM...)
}

func TestTheStoreKeepsOnlyWhatItCanServe(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	h := handler{s}
	const name = "a." + zone
	far := f.clock().Add(time.Hour)
	row(t, s, name, "a", far, "not a record")
	_, err := s.newest(t.Context(), name)
	require.ErrorIs(t, err, ErrNotKept)
	_, err = h.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: name}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	blob := pemOf(t)
	block, _ := pem.Decode(blob)
	chain := pem.EncodeToMemory(block)
	ref := &cmv1.SecretRef{Name: leafPrefix + "x"}
	require.ErrorIs(t, keepErr(t, s, &cmv1.Issued{Name: "a.example.com", Chain: chain, Key: ref}), cmclient.ErrNotZone)
	require.Error(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: []byte("x"), Key: ref}))
	require.ErrorContains(t, keepErr(t, s, &cmv1.Issued{Name: "b." + zone, Chain: chain, Key: ref}), "does not name it")
	require.ErrorContains(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: &cmv1.SecretRef{}}), "names no secret")
	require.NoError(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: ref}))
	got, err := h.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: name}))
	require.NoError(t, err)
	require.Equal(t, ref.GetName(), got.Msg.GetKey().GetName())

	// A CHAIN WHOSE KEY CM DOES NOT HOLD is never handed out: cm orders one it can
	// serve.
	served, err := f.client(t).Certificate(t.Context(), name)
	require.NoError(t, err)
	require.False(t, slices.Equal(block.Bytes, served.Certificate[0]), "a chain was handed out without its key")
	f.verify(t, served, name)

	// AN EXPIRED ISSUANCE GOES, with its key, once a newer one is kept.
	require.NoError(t, f.nodes[0].secrets.Set(t.Context(), leafKey, leafPrefix+"old", []byte("key")))
	row(t, s, name, leafPrefix+"old", far, string(chain))
	f.advance(2 * time.Hour)
	require.NoError(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: ref}))
	_, err = f.nodes[0].secrets.Get(t.Context(), leafPrefix+"old")
	require.ErrorIs(t, err, secrets.ErrNotFound, "an expired issuance's key was kept")
}

func TestChallengesAreOnePerPresentationAndWaitedFor(t *testing.T) {
	f := newFleet(t, 0, false)
	a, b := f.challenges(t), f.challenges(t)
	a.Wait(2 * time.Second)
	const name = "c." + zone
	require.NoError(t, a.Present(t.Context(), name, "v"))
	require.NoError(t, b.Present(t.Context(), name, "v"))
	values, err := a.Challenges(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, []string{"v", "v"}, values, "two orders presenting one value hold two entries")
	require.NoError(t, b.CleanUp(t.Context(), name, "v"))
	require.NoError(t, b.CleanUp(t.Context(), name, "v"), "withdrawing twice is nothing")
	values, err = a.Challenges(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, []string{"v"}, values, "b withdrew only its own")

	// EXPIRED, nothing answers, after the wait.
	f.advance(cmclient.ChallengeTTL + time.Second)
	a.Wait(50 * time.Millisecond)
	_, err = a.Challenges(t.Context(), name)
	require.ErrorIs(t, err, cmclient.ErrNoValue)

	// A VALUE ARRIVING DURING THE WAIT is answered.
	a.Wait(5 * time.Second)
	go func() {
		time.Sleep(200 * time.Millisecond)
		b.Present(context.Background(), "late."+zone, "w")
	}()
	values, err = a.Challenges(t.Context(), "late."+zone)
	require.NoError(t, err)
	require.Equal(t, []string{"w"}, values)

	_, err = cmclient.ChallengesIn(t.Context(), nil, f.clock)
	require.ErrorIs(t, err, cmclient.ErrNoChallenges)
}
