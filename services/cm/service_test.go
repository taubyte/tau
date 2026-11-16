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
	"github.com/stretchr/testify/require"

	"github.com/stretchr/testify/assert"
	"github.com/taubyte/tau/core/kvdb"
	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	kvdbmock "github.com/taubyte/tau/pkg/kvdb/mock"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/keyring"
	"google.golang.org/protobuf/proto"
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
	db      kvdb.Instance
	cfg     Config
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

func (f *fleet) challenges(t *testing.T) *Challenges {
	t.Helper()
	c, err := ChallengesIn(t.Context(), f.chStore, f.clock)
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
// converges them to, and a keyring.
func newFleet(t *testing.T, n int, wildcard bool) *fleet {
	t.Helper()
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	t.Setenv("PEBBLE_AUTHZREUSE", "0")
	mn := peertest.Net(t)
	database, err := kvdbmock.New().New(nil, Name, 0)
	require.NoError(t, err)
	f := &fleet{mn: mn, ring: keyringOn(t, mn), db: database, now: time.Now(), chStore: pkgcache.NewMemStore(), txt: &records{m: map[string][]string{}}}

	logger := log.New(io.Discard, "", 0)
	store := db.NewMemoryStore()
	f.ca = ca.New(logger, store, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "default"}})

	reader := f.challenges(t)
	reader.wait = 0
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	answers := mdns.HandlerFunc(func(w mdns.ResponseWriter, r *mdns.Msg) {
		m := new(mdns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		name := strings.TrimSuffix(q.Name, ".")
		if q.Qtype == mdns.TypeA && !under(zone, name) {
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

	f.cfg = Config{Certificate: CertificateConfig{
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
// the fleet's keyring, which it finds by discovery.
func (f *fleet) add(t *testing.T) *Store {
	t.Helper()
	f.nodesMu.Lock()
	cms := slices.Clone(f.cms)
	f.nodesMu.Unlock()
	in := servicetest.New(t, f.mn, append([]*servicetest.Instance{f.ring}, cms...)...)
	s, err := Open(servicetest.As(in, Name), heardDB{f.db, f}, f.cfg, f.challenges(t), WithClock(f.clock), WithStoreLogger(t.Logf))
	require.NoError(t, err)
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
func (f *fleet) client(t *testing.T, opts ...ClientOption) *Client {
	t.Helper()
	c, err := NewClient(f.host(t), fleetAt{f}, f.cfg, append([]ClientOption{WithLogger(t.Logf)}, opts...)...)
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

// heardDB is the fleet's database as replication would make it: every write any cm
// node commits is heard by every node's store, as each node's own database's
// observer would hear it.
type heardDB struct {
	kvdb.Instance
	f *fleet
}

func (d heardDB) Put(ctx context.Context, key string, value []byte) error {
	err := d.Instance.Put(ctx, key, value)
	if err == nil {
		for _, s := range d.f.stores() {
			s.Put(strings.TrimPrefix(key, "/"), value)
		}
	}
	return err
}

func (d heardDB) Delete(ctx context.Context, key string) error {
	err := d.Instance.Delete(ctx, key)
	if err == nil {
		for _, s := range d.f.stores() {
			s.Delete(strings.TrimPrefix(key, "/"))
		}
	}
	return err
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
	keys, err := f.db.List(t.Context(), certPrefix+name+"/")
	require.NoError(t, err)
	return len(keys)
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
	all, err := f.db.List(t.Context(), sealedRoot)
	require.NoError(t, err)
	for _, k := range all {
		v, err := f.db.Get(t.Context(), k)
		require.NoError(t, err)
		require.NotContains(t, string(v), "PRIVATE KEY", "a key was kept in the clear")
	}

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
	values, err := f.challenges(t).values(t.Context(), "build.tau.example.io")
	require.NoError(t, err)
	require.Empty(t, values)

	// A NAME OUTSIDE THE ZONE is refused before any node is asked.
	_, err = c.Certificate(t.Context(), "shop.example.com")
	require.ErrorIs(t, err, ErrNotZone)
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
	require.Eventually(t, func() bool { return a.w.Live() == 2 }, 30*time.Second, 20*time.Millisecond, "the client never held a session on each cm node")
	_, err := a.Certificate(t.Context(), name)
	require.NoError(t, err)

	// THE OTHER CM NODE ORDERS ITS OWN, as one that had not seen the first would.
	ordered, err := f.nodes[1].ordered(name, custom{})
	require.NoError(t, err)
	require.Equal(t, 2, f.kept(t, name))
	newest, _, err := f.nodes[0].newestWithKey(t.Context(), name, &protocolcache.Depends{})
	require.NoError(t, err)
	require.Equal(t, ordered.leaf.Raw, newest.leaf.Raw)

	// A NODE CACHING ONE is told once the newer issuance's key is kept, and reads it.
	require.Eventually(t, func() bool {
		got, err := a.Certificate(t.Context(), name)
		return err == nil && slices.Equal(got.Certificate[0], newest.leaf.Raw)
	}, 10*time.Second, 20*time.Millisecond, "a node holding a certificate was never told of a newer one")
}

// An issuance is handed out only once its key is kept (D46): a newer chain whose key
// is not kept yet is passed over, and the arrival of its key is what a reader is
// told of.
func TestAnIssuanceIsHandedOutOnlyOnceItsKeyIsKept(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	const name = "two-step." + zone
	first, _, _, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err)

	pending := proto.Clone(first.record).(*cmv1.Issued)
	pending.Key = &cmv1.SecretRef{Name: leafPrefix + "pending"}
	_, err = s.keep(t.Context(), pending)
	require.NoError(t, err)
	got, _, d, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err)
	require.Equal(t, first.record.GetKey().GetName(), got.record.GetKey().GetName(), "an issuance whose key is not kept was handed out")
	require.True(t, d.Covers("cert/"+name+"/x"), "a read depends on the name's issuances")
	require.True(t, d.Covers("secrets/leaf/pending/00000000000000000001-ab"), "and on the key of the one it passed over")
}

// A chain kept while its key is on its way from the node that ordered it holds off
// another order of the name for keyArrival; past it, that node is taken to have died.
func TestAnIssuanceWhoseKeyIsOnItsWayIsNotOrderedAgain(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	const name = "arriving." + zone
	first, _, _, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err)
	keys, err := s.db.List(t.Context(), certPrefix+name+"/")
	require.NoError(t, err)
	for _, k := range keys {
		require.NoError(t, s.db.Delete(t.Context(), k))
	}

	pending := proto.Clone(first.record).(*cmv1.Issued)
	pending.Key = &cmv1.SecretRef{Name: leafPrefix + "arriving"}
	_, err = s.keep(t.Context(), pending)
	require.NoError(t, err)
	_, _, d, err := s.obtain(t.Context(), name, custom{})
	require.ErrorIs(t, err, ErrKeyPending, "a chain whose key is on its way was ordered again")
	require.True(t, d.Covers("secrets/leaf/arriving/00000000000000000001-ab"), "the read is told when the key arrives")
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(err)), "a caller asks another cm node: the one that ordered it holds the key")

	f.advance(keyArrival + time.Second)
	got, _, _, err := s.obtain(t.Context(), name, custom{})
	require.NoError(t, err, "a key that never came is an order abandoned")
	require.NotEqual(t, pending.GetKey().GetName(), got.record.GetKey().GetName())
}

// The certificate a node is handed is cached, bound to the name's issuances, so the
// order that made it tells the session nothing; a write under them drops it.
func TestAHandedCertificateIsCachedUntilAChange(t *testing.T) {
	f := newFleet(t, 1, false)
	const name = "told." + zone
	c := f.client(t)
	require.Eventually(t, func() bool { return c.w.Live() == 1 }, 30*time.Second, 20*time.Millisecond, "the client never held a session")
	_, err := c.Certificate(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, 1, c.certs.Len(), "the answer to the order was not cached")
	require.Equal(t, []string{name}, c.Held(), "a gateway holding it does not say so")

	f.nodes[0].Put("cert/"+name+"/x", nil)
	require.Eventually(t, func() bool { return c.certs.Len() == 0 }, 10*time.Second, 20*time.Millisecond,
		"a change kept the certificate it makes stale")
}

// A reader's sessions are cm's own: released on its own protocol, fed by its own
// database's observer, which reaches the store once there is one.
func TestCmsSessionsAreItsOwn(t *testing.T) {
	f := newFleet(t, 1, false)
	c := f.client(t)
	n, err := peers{c}.Dial(f.nodes[0].host.ID())
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.NoError(t, n.Forget(t.Context(), "gone", []uint64{1}), "releasing on a session that is gone is nothing")
	_, err = peers{&Client{host: c.host, locate: at{}}}.Found()
	require.ErrorIs(t, err, ErrNoPeers)

	var h heard
	h.Put("cert/x/1", nil)
	h.Delete("cert/x/1")
	h.store.Store(f.nodes[0])
	h.Put("cert/x/1", nil)
	h.Delete("cert/x/1")

	_, err = keeper{f.nodes[0]}.Load(t.Context(), "x")
	require.ErrorIs(t, err, acme.ErrMiss, "the store decides what to order itself")
}

func TestADueCertificateIsRenewedAndAnOutageKeepsTheOldOne(t *testing.T) {
	f := newFleet(t, 1, false)
	s := f.nodes[0]
	// A CLIENT ON THE CM NODE ITSELF calls it over the route the node keeps to itself.
	c, err := NewClient(s.host, at{peers: []peer.ID{s.host.ID()}}, f.cfg)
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
	database, err := kvdbmock.New().New(nil, "c", 0)
	require.NoError(t, err)
	cfg := func(c CertificateConfig) Config { return Config{Certificate: c} }
	acmeOn := pkgcertificate.ACME{Enabled: true}
	on := cfg(CertificateConfig{ACME: acmeOn, Zone: zone})

	_, err = Open(nil, database, on, nil)
	require.ErrorIs(t, err, ErrNoHost)
	_, err = Open(h, nil, on, nil)
	require.ErrorIs(t, err, ErrNoDB)
	open := func(c Config) (*Store, error) {
		s, err := Open(h, database, c, nil)
		if err == nil {
			t.Cleanup(func() { s.Close() })
		}
		return s, err
	}
	_, err = open(cfg(CertificateConfig{Zone: zone}))
	require.NoError(t, err, "a cloud that issues nothing still proves its domains")
	_, err = open(cfg(CertificateConfig{}))
	require.ErrorIs(t, err, ErrNoZone)
	_, err = open(cfg(CertificateConfig{ACME: acmeOn}))
	require.ErrorIs(t, err, ErrNoZone)
	_, err = open(cfg(CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: "tls-alpn-01"}))
	require.ErrorContains(t, err, "neither")
	_, err = open(cfg(CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: ChallengeHTTP, Wildcard: true}))
	require.ErrorContains(t, err, "dns-01 only")

	// A CLOUD THAT ISSUES NOTHING orders nothing and has no account to answer from.
	quiet, err := open(cfg(CertificateConfig{Zone: zone}))
	require.NoError(t, err)
	_, _, _, err = quiet.obtain(t.Context(), "a."+zone, custom{})
	require.ErrorIs(t, err, ErrDisabled)
	_, err = quiet.thumbprint(t.Context())
	require.ErrorIs(t, err, ErrDisabled)
	require.ErrorIs(t, unwire(wire(ErrDisabled)), ErrDisabled)
	require.ErrorIs(t, unwire(wire(ErrUnproven)), ErrUnproven)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(errors.New("x"))))

	// DNS-01 WITHOUT A STORE to present in is refused; HTTP-01 needs none.
	dns, err := open(cfg(CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: ChallengeDNS}))
	require.NoError(t, err)
	_, err = dns.acmeIssuer(t.Context())
	require.ErrorIs(t, err, ErrNoChallenges)
	http01, err := open(cfg(CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: ChallengeHTTP}))
	require.NoError(t, err)
	_, err = http01.acmeIssuer(t.Context())
	require.NoError(t, err)

	// WHAT AN ISSUER HANDS OVER is kept only whole, and only where it can be sealed.
	require.ErrorContains(t, keeper{http01}.Keep(t.Context(), "a."+zone, []byte("no pem")), "no chain")
	unsealable, err := Open(h, failingDB{}, on, nil)
	require.NoError(t, err)
	t.Cleanup(func() { unsealable.Close() })
	require.ErrorContains(t, keeper{unsealable}.Keep(t.Context(), "a."+zone, pemOf(t)), "down")

	// A KEY THAT CANNOT BE KEPT takes its chain back out: no issuance stays without it.
	certs, err := kvdbmock.New().New(nil, "certs", 0)
	require.NoError(t, err)
	keyless, err := Open(h, secretsDown{certs}, on, nil)
	require.NoError(t, err)
	t.Cleanup(func() { keyless.Close() })
	require.ErrorContains(t, keeper{keyless}.Keep(t.Context(), "a."+zone, pemOf(t)), "keeping the key")
	_, err = keyless.newest(t.Context(), "a."+zone)
	require.ErrorIs(t, err, ErrNotKept, "a chain was kept without its key")
	require.NoError(t, keeper{http01}.Keep(t.Context(), "a."+zone, pemOf(t)))

	// CLIENTS.
	none := at{}
	_, err = NewClient(nil, none, on)
	require.ErrorIs(t, err, ErrNoHost)
	_, err = NewClient(h.Peer().Host(), none, cfg(CertificateConfig{ACME: acmeOn}))
	require.ErrorIs(t, err, ErrNoZone)
	c, err := NewClient(h.Peer().Host(), none, on)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	c.timeout = 20 * time.Millisecond
	_, ok := c.Challenge("tok")
	require.False(t, ok, "a client reaching no cm node answers no challenge")
	_, err = c.Certificate(t.Context(), "a."+zone)
	require.ErrorIs(t, err, ErrNoPeers)
}

// failingDB is cm's database failing every read and write.
type failingDB struct{ kvdb.Instance }

func (failingDB) Get(context.Context, string) ([]byte, error)    { return nil, errDown }
func (failingDB) Put(context.Context, string, []byte) error      { return errDown }
func (failingDB) Delete(context.Context, string) error           { return errDown }
func (failingDB) List(context.Context, string) ([]string, error) { return nil, errDown }

var errDown = errors.New("down")

// secretsDown is a database refusing every write of a secret, and nothing else.
type secretsDown struct{ kvdb.Instance }

func (d secretsDown) Put(ctx context.Context, key string, v []byte) error {
	if strings.HasPrefix(key, sealedRoot) {
		return errDown
	}
	return d.Instance.Put(ctx, key, v)
}

// keepErr is what keep answers rec with.
func keepErr(t *testing.T, s *Store, rec *cmv1.Issued) error {
	t.Helper()
	_, err := s.keep(t.Context(), rec)
	return err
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
	require.NoError(t, f.db.Put(t.Context(), certKey(name, far, "a"), []byte("not a record")))
	_, err := s.newest(t.Context(), name)
	require.ErrorIs(t, err, ErrNotKept)
	_, err = h.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: name}))
	require.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	blob := pemOf(t)
	block, _ := pem.Decode(blob)
	chain := pem.EncodeToMemory(block)
	ref := &cmv1.SecretRef{Name: leafPrefix + "x"}
	require.ErrorIs(t, keepErr(t, s, &cmv1.Issued{Name: "a.example.com", Chain: chain, Key: ref}), ErrNotZone)
	require.Error(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: []byte("x"), Key: ref}))
	require.ErrorContains(t, keepErr(t, s, &cmv1.Issued{Name: "b." + zone, Chain: chain, Key: ref}), "does not name it")
	require.ErrorContains(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: &cmv1.SecretRef{}}), "names no secret")
	require.NoError(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: ref}))
	got, err := h.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: name}))
	require.NoError(t, err)
	require.Equal(t, ref.GetName(), got.Msg.GetKey().GetName())

	// A CHAIN WHOSE KEY CM DOES NOT HOLD is never handed out: once its key is past
	// arriving, cm orders one it can serve.
	f.advance(keyArrival + time.Second)
	served, err := f.client(t).Certificate(t.Context(), name)
	require.NoError(t, err)
	require.False(t, slices.Equal(block.Bytes, served.Certificate[0]), "a chain was handed out without its key")
	f.verify(t, served, name)

	// AN EXPIRED ISSUANCE GOES, with its key, once a newer one is kept.
	require.NoError(t, f.nodes[0].secrets.Set(t.Context(), leafKey, leafPrefix+"old", []byte("key")))
	require.NoError(t, f.db.Put(t.Context(), certKey(name, far, "z"), mustMarshal(t, &cmv1.Issued{Name: name, Chain: chain, Key: &cmv1.SecretRef{Name: leafPrefix + "old"}})))
	f.advance(2 * time.Hour)
	require.NoError(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: ref}))
	_, err = f.nodes[0].secrets.Get(t.Context(), leafPrefix+"old")
	require.ErrorIs(t, err, secrets.ErrNotFound, "an expired issuance's key was kept")
}

func mustMarshal(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func TestChallengesAreOnePerPresentationAndWaitedFor(t *testing.T) {
	f := newFleet(t, 0, false)
	a, b := f.challenges(t), f.challenges(t)
	a.wait = 2 * time.Second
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
	f.advance(ChallengeTTL + time.Second)
	a.wait = 50 * time.Millisecond
	_, err = a.Challenges(t.Context(), name)
	require.ErrorIs(t, err, ErrNoValue)

	// A VALUE ARRIVING DURING THE WAIT is answered.
	a.wait = 5 * time.Second
	go func() {
		time.Sleep(200 * time.Millisecond)
		b.Present(context.Background(), "late."+zone, "w")
	}()
	values, err = a.Challenges(t.Context(), "late."+zone)
	require.NoError(t, err)
	require.Equal(t, []string{"w"}, values)

	_, err = ChallengesIn(t.Context(), nil, f.clock)
	require.ErrorIs(t, err, ErrNoChallenges)
}
