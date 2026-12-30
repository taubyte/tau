package cm

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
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
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	pkgcache "github.com/taubyte/tau/pkg/cache"
	pkgcertificate "github.com/taubyte/tau/pkg/certificate"
	"github.com/taubyte/tau/pkg/certificate/acme"
	"github.com/taubyte/tau/pkg/certificate/acme/acmetest"
	"github.com/taubyte/tau/pkg/proto/codec"
	cmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/cm/v1/cmv1connect"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	protocolcachev1 "github.com/taubyte/tau/pkg/proto/gen/tau/protocolcache/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/raft"
	"github.com/taubyte/tau/pkg/raftsql"
	cmclient "github.com/taubyte/tau/services/cm/client"
	keyringclient "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/keyringtest"
)

const zone = "tau.example.io"

// The CA is pebble, in process. Its resolver answers `_acme-challenge` TXT
// lookups from its own node's copy of the challenge values, replicated from the
// cm nodes', which is exactly what a dns node does, and A lookups outside the zone from loopback, where a server
// answers HTTP-01 for a custom domain's name.

type fleet struct {
	mn *taupeer.Mocknet
	// ring runs the keyring cm nodes find by discovery; others are every other node
	// of the test, which a cm node started later is connected to.
	ring    *servicetest.Instance
	cms     []*servicetest.Instance
	others  []*servicetest.Instance
	db      *raftsql.Database
	cfg     cmclient.Config
	nodes   []*Store
	ca      *acmetest.CA
	txt     *records
	http01  atomic.Pointer[cmclient.Certificates]
	dns     atomic.Pointer[reader]
	now     time.Time
	nowMu   sync.Mutex
	nodesMu sync.Mutex
}

// Now is the fleet's time, which a test moves by hand.
func (f *fleet) Now() time.Time {
	f.nowMu.Lock()
	defer f.nowMu.Unlock()
	return f.now
}

func (f *fleet) advance(d time.Duration) {
	f.nowMu.Lock()
	f.now = f.now.Add(d)
	f.nowMu.Unlock()
}

func (f *fleet) peers() []peer.ID {
	f.nodesMu.Lock()
	defer f.nodesMu.Unlock()
	var out []peer.ID
	for _, n := range f.nodes {
		out = append(out, n.host.ID())
	}
	return out
}

// reachFor is how long a caller that must get through waits for a cm node it cannot
// reach yet: longer than the network's longest cut.
const reachFor = 3 * time.Second

// reaching is n, waiting for what it cannot reach yet as long as a caller that must
// get through does.
func reaching(n *servicetest.Instance) *servicetest.Instance {
	rpc.SetRetry(n.Node, rpc.Retry{First: 5 * time.Millisecond, Max: 20 * time.Millisecond, For: reachFor})
	return n
}

// node is a node of the test that runs no cm, once its discovery finds every cm
// node, waiting for one as reaching does.
func (f *fleet) node(t *testing.T) *servicetest.Instance {
	t.Helper()
	f.nodesMu.Lock()
	cms := slices.Clone(f.cms)
	f.nodesMu.Unlock()
	n := reaching(servicetest.New(t, f.mn, cms...))
	f.nodesMu.Lock()
	f.others = append(f.others, n)
	f.nodesMu.Unlock()
	servicetest.Finds(t, n, Protocol, f.peers()...)
	return n
}

// issuing is what Challenges reads off a node of a cloud issuing certificates.
var issuing = cmclient.HostConfig{CM: cmclient.Config{Certificate: cmclient.CertificateConfig{ACME: pkgcertificate.ACME{Enabled: true}}}}

// challenges is a copy of the DNS-01 values on a node of the test that runs no cm,
// as a dns node holds one.
func (f *fleet) challenges(t *testing.T) *cmclient.Challenges {
	t.Helper()
	return f.copyOn(t, f.node(t))
}

// copyOn is n's own copy of the DNS-01 values, stamped by the fleet's clock. Opening
// one pulls the copies the cm nodes hold, a call the network may fail.
func (f *fleet) copyOn(t *testing.T, n *servicetest.Instance) *cmclient.Challenges {
	t.Helper()
	c, err := rpctest.Again(t, func() (*cmclient.Challenges, error) { return cmclient.New(n).Challenges(t.Context(), issuing, f) })
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// keyringOn runs a keyring of one node on mn, and waits until it has made the ring
// cm's keys are stored in.
func keyringOn(t *testing.T, mn *taupeer.Mocknet) *servicetest.Instance {
	t.Helper()
	ring := servicetest.New(t, mn)
	keyringtest.Serve(t, ring).Ringed(t)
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
	mn := peertest.Net(t)
	f := &fleet{mn: mn, ring: keyringOn(t, mn), now: time.Now(), txt: &records{m: map[string][]string{}}}
	f.db = database(t, f.ring, replicated{f})
	f.ca = acmetest.Start(t, acmetest.Config{})

	f.dns.Store(f.reader(t))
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
			values, _ := f.dns.Load().copy.Challenges(context.Background(), fqdn)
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
		gateway := f.http01.Load()
		token, ok := strings.CutPrefix(r.URL.Path, "/.well-known/acme-challenge/")
		if gateway == nil || !ok {
			http.NotFound(w, r)
			return
		}
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if a, err := gateway.Challenge(r.Context(), host, token); err == nil {
			io.WriteString(w, a)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(challenge.Close)
	f.ca.Validate(challenge.Listener.Addr().(*net.TCPAddr).Port, l.Addr().String())

	f.cfg = cmclient.Config{Certificate: cmclient.CertificateConfig{
		ACME:     f.ca.ACME(),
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
	in := reaching(servicetest.New(t, f.mn, append([]*servicetest.Instance{f.ring}, cms...)...))
	s, err := Open(servicetest.As(in, Name), f.db, f.cfg, f.copyOn(t, in), WithClock(f.Now), WithStoreLogger(t.Logf))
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
func (f *fleet) client(t *testing.T, opts ...cmclient.CertificatesOption) *cmclient.Certificates {
	t.Helper()
	return f.clientOn(t, f.node(t), opts...)
}

// clientOn is n's client of the fleet's cm nodes.
func (f *fleet) clientOn(t *testing.T, n *servicetest.Instance, opts ...cmclient.CertificatesOption) *cmclient.Certificates {
	t.Helper()
	c, err := cmclient.New(n).Certificates(f.cfg, append([]cmclient.CertificatesOption{cmclient.WithLogger(t.Logf)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	return c
}

// connect connects every node of the test to every cm node, and waits until each
// finds them all, so one started after a client is reached by it too.
func (f *fleet) connect(t *testing.T) {
	t.Helper()
	require.NoError(t, f.mn.LinkAll())
	f.nodesMu.Lock()
	cms, others := slices.Clone(f.cms), slices.Clone(f.others)
	f.nodesMu.Unlock()
	for _, cm := range cms {
		for _, n := range others {
			// A DIAL THE NETWORK CUT is dialled again once the cut heals.
			var err error
			require.True(t, within(reachFor, func() bool {
				err = n.Host().Connect(t.Context(), cm.Host().Peerstore().PeerInfo(cm.ID()))
				return err == nil
			}), "a node never reached a cm node: %v", err)
		}
	}
	for _, n := range others {
		servicetest.Finds(t, n, Protocol, f.peers()...)
	}
	if f.dns.Load() != nil {
		f.listens(t)
	}
}

// reader is a copy of the DNS-01 values on a node of the test that runs no cm; the
// fleet's dns is the one the CA's DNS lookups are answered from.
type reader struct {
	node *servicetest.Instance
	copy *cmclient.Challenges
}

func (f *fleet) reader(t *testing.T) *reader {
	t.Helper()
	n := f.node(t)
	return &reader{node: n, copy: f.copyOn(t, n)}
}

// listens waits until the copy the CA's DNS lookups are answered from is linked to
// every cm node's. A copy whose first stream to another was refused is never linked
// to it, and hears what it presents only at the next resync, a minute later: a
// reader the network left unlinked is replaced by one on a node of its own.
func (f *fleet) listens(t *testing.T) {
	t.Helper()
	topic := pkgcache.Topic(cmclient.Protocol)
	for {
		r := f.dns.Load()
		f.nodesMu.Lock()
		cms := slices.Clone(f.cms)
		f.nodesMu.Unlock()
		if within(10*time.Second, func() bool {
			for _, cm := range cms {
				if !slices.Contains(r.node.Messaging().ListPeers(topic), cm.ID()) || !slices.Contains(cm.Messaging().ListPeers(topic), r.node.ID()) {
					return false
				}
			}
			return true
		}) {
			return
		}
		var faults uint64
		for _, cm := range cms {
			faults += f.mn.Faulted(r.node.ID(), cm.ID())
		}
		require.NotZero(t, faults, "the DNS reader's copy and a cm node's never linked")
		f.dns.Store(f.reader(t))
	}
}

func (f *fleet) verify(t *testing.T, cert tls.Certificate, name string) {
	t.Helper()
	_, err := cert.Leaf.Verify(x509.VerifyOptions{DNSName: name, Roots: f.ca.Roots(t), Intermediates: f.ca.Intermediates(t)})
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

func (f following) Leadership() (raft.Leadership, bool) {
	lead, _ := f.Cluster.Leadership()
	return lead, false
}

// database is a cm database on a group of one, which leads it.
func database(t *testing.T, n taupeer.Node, changes raftsql.Changes) *raftsql.Database {
	t.Helper()
	db, err := raftsql.Open(t.Context(), raftsql.Config{Root: t.TempDir(), Name: Name, Protocol: Protocol, Groups: raft.MockGroups{}, Node: n, Changes: changes})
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
	require.NoError(t, f.db.Reads().QueryRow(t.Context(), `SELECT count(*) FROM named WHERE name = ?`, name).Scan(&n))
	return n
}

// obtained is what s answers an obtain of name with, asked again while the answer
// is one its caller sends again: s reaches the keyring, and a leader, over the
// network.
func obtained(t *testing.T, s *Store, name string) (*kept, error) {
	t.Helper()
	return rpctest.Again(t, func() (*kept, error) {
		k, _, _, err := s.obtain(t.Context(), name)
		return k, err
	})
}

// faults is how many faults the network has made between the nodes of stores and the
// keyring's. It only grows: unchanged across a step, no fault touched what the step
// sent between them.
func (f *fleet) faults(stores ...*Store) uint64 {
	ids := []peer.ID{f.ring.ID()}
	for _, s := range stores {
		ids = append(ids, s.host.ID())
	}
	var n uint64
	for i, a := range ids {
		for _, b := range ids[i+1:] {
			n += f.mn.Faulted(a, b)
		}
	}
	return n
}

// within reports whether cond holds within d, asked every 50ms.
func within(d time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// secret is s's secret called name, read again while the read is one its caller
// sends again: it is opened with the keyring's help, over the network.
func secret(t *testing.T, s *Store, name string) ([]byte, error) {
	t.Helper()
	return rpctest.Again(t, func() ([]byte, error) { return s.secrets.Get(t.Context(), name) })
}

// heldRows is how many issuances a project's certificate has kept.
func (f *fleet) heldRows(t *testing.T, project, id string) int {
	t.Helper()
	if ok, err := f.nodes[0].ready(t.Context()); err != nil || !ok {
		require.NoError(t, err)
		return 0
	}
	var n int
	require.NoError(t, f.db.Reads().QueryRow(t.Context(), `SELECT count(*) FROM held WHERE project = ? AND certificate = ?`, project, id).Scan(&n))
	return n
}

func TestCmOrdersWhatANodeAsksForAndHandsEveryNodeTheSame(t *testing.T) {
	f := newFleet(t, 2, false)
	c := f.client(t)

	// A CLOUD ANSWERING WITH NO WILDCARD orders each name its own, a name in a
	// deployment's domain too.
	for name, served := range map[string]string{
		"build.tau.example.io":    "build.tau.example.io",
		"api.shop.tau.example.io": "api.shop.tau.example.io",
	} {
		cert, err := rpctest.Again(t, func() (*tls.Certificate, error) {
			return c.GetCertificate(&tls.ClientHelloInfo{ServerName: strings.ToUpper(name) + "."})
		})
		require.NoError(t, err, name)
		f.verify(t, *cert, name)
		require.Equal(t, []string{served}, cert.Leaf.DNSNames)

		// ANOTHER NODE IS HANDED THE SAME ONE: cm orders once.
		other := f.client(t)
		again, err := rpctest.Again(t, func() (tls.Certificate, error) { return other.Certificate(t.Context(), name) })
		require.NoError(t, err)
		require.Equal(t, cert.Certificate[0], again.Certificate[0])
		require.Equal(t, 1, f.kept(t, served))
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

	// ONE ACCOUNT, minted by cm, whose key answers no token by itself: nothing here
	// was proved by HTTP-01, so no challenge is open to answer.
	_, err = rpctest.Again(t, func() (string, error) { return c.Challenge(t.Context(), "build.tau.example.io", "tok") })
	require.ErrorIs(t, err, cmclient.ErrNoAnswer)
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

func TestWildcardsAnswerEveryServiceNameAndEachDeploymentsNames(t *testing.T) {
	f := newFleet(t, 1, true)
	c := f.client(t)
	certificate := func(name string) (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
	}

	cert, err := certificate("dns.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, []string{"*.tau.example.io"}, cert.Leaf.DNSNames)
	f.verify(t, cert, "dns.tau.example.io")

	other, err := certificate("build.tau.example.io")
	require.NoError(t, err)
	require.Equal(t, cert.Certificate[0], other.Certificate[0], "the one wildcard, not a second issuance")

	// A deployment's names share its domain's wildcard, not the zone's, and in a
	// region the domain it has there.
	for name, served := range map[string]string{
		"api.shop.tau.example.io":    "*.shop.tau.example.io",
		"api.shop.eu.tau.example.io": "*.shop.eu.tau.example.io",
	} {
		generated, err := certificate(name)
		require.NoError(t, err)
		require.Equal(t, []string{served}, generated.Leaf.DNSNames)
		f.verify(t, generated, name)
	}

	kept, err := handler{f.nodes[0]}.Certificate(t.Context(), connect.NewRequest(&cmv1.CertificateRequest{Name: "Web.shop.tau.example.io."}))
	require.NoError(t, err)
	require.Equal(t, "*.shop.tau.example.io", kept.Msg.GetName(), "the certificate that serves the name, not one of its own")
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
			cert, err := rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(context.Background(), name) })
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
	_, err := rpctest.Again(t, func() (tls.Certificate, error) { return a.Certificate(t.Context(), name) })
	require.NoError(t, err)

	// THE LEADER ORDERS ANOTHER, as a renewal does.
	ordered, err := rpctest.Again(t, func() (*kept, error) { return f.nodes[0].ordered(name) })
	require.NoError(t, err)
	require.Equal(t, 2, f.kept(t, name))
	newest, err := rpctest.Again(t, func() (*kept, error) {
		k, _, err := f.nodes[0].newestWithKey(t.Context(), name, &protocolcache.Depends{})
		return k, err
	})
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
	first, err := obtained(t, s, name)
	require.NoError(t, err)

	gone := proto.Clone(first.record).(*cmv1.Issued)
	gone.Key = &cmv1.SecretRef{Name: leafPrefix + "gone"}
	require.NoError(t, s.keep(t.Context(), gone))
	var d protocolcache.Depends
	got, err := rpctest.Again(t, func() (*kept, error) {
		k, _, read, err := s.obtain(t.Context(), name)
		d = read
		return k, err
	})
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

	_, _, _, err := follower.obtain(t.Context(), name)
	require.ErrorIs(t, err, errElsewhere, "a follower ordered")
	obtain := func() (*connect.Response[cmv1.Obtained], error) {
		return rpctest.Again(t, func() (*connect.Response[cmv1.Obtained], error) {
			return handler{follower}.Obtain(t.Context(), connect.NewRequest(&cmv1.ObtainRequest{Name: name}))
		})
	}
	res, err := obtain()
	require.NoError(t, err)
	require.Equal(t, 1, f.kept(t, name))
	held, err := leader.newest(t.Context(), name)
	require.NoError(t, err)
	require.Equal(t, held.record.GetKey().GetName(), res.Msg.GetIssuance(), "the leader's issuance is handed on")
	again, err := obtain()
	require.NoError(t, err)
	require.Equal(t, res.Msg.GetIssuance(), again.Msg.GetIssuance(), "kept, a follower answers itself")

	require.NoError(t, rpctest.Sent(t, func() error {
		return follower.secrets.Set(t.Context(), leafKey, leafPrefix+"set-by-a-follower", []byte("k"))
	}))
	got, err := secret(t, leader, leafPrefix+"set-by-a-follower")
	require.NoError(t, err)
	require.Equal(t, "k", string(got))
	require.NoError(t, rpctest.Sent(t, func() error { return follower.secrets.Delete(t.Context(), leafPrefix+"set-by-a-follower") }))
	_, err = secret(t, leader, leafPrefix+"set-by-a-follower")
	require.ErrorIs(t, err, keyringclient.ErrNotFound)

	// A REQUEST ALREADY SENT ON is not sent again: the leadership is moving.
	moved := raftsql.Sent(&cmv1.ObtainRequest{Name: "moved." + zone})
	_, err = handler{follower}.Obtain(t.Context(), moved)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, err, raftsql.ErrMoving)
	_, err = sealedHandler{follower}.Put(t.Context(), raftsql.Sent(&cmv1.SealedPut{Name: "x", Sealed: &keyringv1.Sealed{}}))
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err), "a follower wrote a sealed secret handed to it")

	// A FOLLOWER WHOSE LEADER IS UNKNOWN writes nothing.
	lost := &Store{host: follower.host, group: lostLeader{f.db.Group()}}
	_, err = lost.leader(nil)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
	require.ErrorIs(t, err, raftsql.ErrNoLeader)
}

// lostLeader is a member of a group with no leader it knows of.
type lostLeader struct{ raft.Cluster }

func (lostLeader) IsLeader() bool           { return false }
func (lostLeader) Leader() (peer.ID, error) { return "", errDown }

func (l lostLeader) Leadership() (raft.Leadership, bool) {
	lead, _ := l.Cluster.Leadership()
	return lead, false
}

// undeletable is cm's sealed secrets refusing every delete.
type undeletable struct{ keyringclient.Store }

func (undeletable) Delete(context.Context, string) error { return errDown }

// A due certificate a follower holds is renewed by the leader, which the follower
// asks to.
func TestAFollowerHoldingADueCertificateHasTheLeaderRenewIt(t *testing.T) {
	f := newFleet(t, 2, false)
	leader, follower := f.nodes[0], f.nodes[1]
	const name = "due." + zone
	first, err := obtained(t, leader, name)
	require.NoError(t, err)
	f.advance(first.leaf.NotAfter.Sub(first.leaf.NotBefore) * 3 / 4)
	// A RENEWAL ASKED FOR OVER A NETWORK THAT FAILED IT is lost, and the next read of
	// the due certificate asks again: only a renewal no fault touched must land.
	for {
		faults := f.faults(follower, leader)
		due, err := obtained(t, follower, name)
		require.NoError(t, err, "the held certificate answers")
		require.Equal(t, first.leaf.Raw, due.leaf.Raw)
		landed := within(30*time.Second, func() bool { return f.kept(t, name) == 2 })
		renewed(t, follower)
		renewed(t, leader)
		if landed {
			return
		}
		require.NotEqual(t, faults, f.faults(follower, leader), "the leader never renewed it")
	}
}

// The certificate a node is handed is cached, bound to the name's issuances, so the
// order that made it tells the session nothing; a write under them drops it.
func TestAHandedCertificateIsCachedUntilAChange(t *testing.T) {
	f := newFleet(t, 1, false)
	const name = "told." + zone
	n := f.node(t)
	c := f.clientOn(t, n)
	// A SESSION IS AN INSTANT: only a read the network between the client and cm
	// carried whole says the session it was bound to stayed live.
	for {
		require.Eventually(t, func() bool { return c.Sessions() == 1 }, 30*time.Second, 20*time.Millisecond, "the client never held a session")
		before := f.mn.Faulted(n.ID(), f.cms[0].ID())
		_, err := rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
		require.NoError(t, err)
		cached, held := c.Cached(), c.Held()
		if f.mn.Faulted(n.ID(), f.cms[0].ID()) == before {
			require.Equal(t, 1, cached, "the answer to the order was not cached")
			require.Equal(t, []string{name}, held, "a gateway holding it does not say so")
			break
		}
	}

	f.nodes[0].Changed(certificateKey(name, "x"))
	require.Eventually(t, func() bool { return c.Cached() == 0 }, 10*time.Second, 20*time.Millisecond,
		"a change kept the certificate it makes stale")
}

// A reader's sessions are cm's own: released on its own protocol, fed by its own
// database's changes, which reach the store once there is one.
func TestCmsSessionsAreItsOwn(t *testing.T) {
	f := newFleet(t, 1, false)
	reader := f.node(t)
	conn, err := rpc.NewClient(reader.Host(), f.nodes[0].host.ID(), Protocol)
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	svc := cmv1connect.NewCertificateServiceClient(conn.HTTP(), conn.URL(), codec.Option())
	_, err = rpctest.Again(t, func() (*connect.Response[protocolcachev1.ForgetResponse], error) {
		return svc.Forget(t.Context(), connect.NewRequest(&protocolcachev1.ForgetRequest{Session: "gone", Entries: []uint64{1}}))
	})
	require.NoError(t, err, "releasing on a session that is gone is nothing")
	lone, err := cmclient.New(servicetest.New(t, f.mn)).Certificates(f.cfg)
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
	c, err := cmclient.New(f.cms[0]).Certificates(f.cfg)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	const name = "r." + zone
	certificate := func() (tls.Certificate, error) {
		return rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
	}

	first, err := rpctest.Again(t, func() (*tls.Certificate, error) {
		return c.TLSConfig().GetCertificate(&tls.ClientHelloInfo{ServerName: name})
	})
	require.NoError(t, err)

	// DUE: the held one answers while cm orders its successor.
	f.advance(first.Leaf.NotAfter.Sub(first.Leaf.NotBefore) * 3 / 4)
	again, err := certificate()
	require.NoError(t, err)
	require.Equal(t, first.Certificate[0], again.Certificate[0])
	require.Eventually(t, func() bool {
		got, err := c.Certificate(t.Context(), name)
		return err == nil && !got.Leaf.Equal(first.Leaf)
	}, 30*time.Second, 50*time.Millisecond, "the renewed certificate replaces it")

	// THE CA GONE, a due certificate is still handed out. pebble dates what it
	// issues by the real clock, so the renewed one is due by the advanced clock.
	f.ca.Close()
	renewed(t, s)
	held, err := s.newest(t.Context(), name)
	require.NoError(t, err)
	got, err := certificate()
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
	db := database(t, h.Peer(), nil)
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
	_, _, _, err = quiet.obtain(t.Context(), "a."+zone)
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	_, err = quiet.challenge(t.Context(), "a."+zone, "tok")
	require.ErrorIs(t, err, cmclient.ErrDisabled)
	require.ErrorIs(t, cmclient.Unwire(wire(cmclient.ErrDisabled)), cmclient.ErrDisabled)
	require.ErrorIs(t, cmclient.Unwire(wire(cmclient.ErrUnproven)), cmclient.ErrUnproven)
	require.Equal(t, connect.CodeUnavailable, connect.CodeOf(wire(errors.New("x"))))

	// ORDERING WITHOUT A STORE to present its challenges in is refused, by DNS-01 or
	// by HTTP-01, and so is answering one.
	dns, err := open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: cmclient.ChallengeDNS}))
	require.NoError(t, err)
	_, err = dns.acmeIssuer(t.Context())
	require.ErrorIs(t, err, cmclient.ErrNoChallenges)
	http01, err := open(cfg(cmclient.CertificateConfig{ACME: acmeOn, Zone: zone, Challenge: cmclient.ChallengeHTTP}))
	require.NoError(t, err)
	_, err = http01.acmeIssuer(t.Context())
	require.ErrorIs(t, err, cmclient.ErrNoChallenges)
	_, err = http01.challenge(t.Context(), "a."+zone, "tok")
	require.ErrorIs(t, err, cmclient.ErrNoChallenges)

	// WHAT AN ISSUER HANDS OVER is kept only whole, its key first: a key that cannot
	// be kept keeps no chain, and a chain that cannot be kept takes its key back out.
	require.ErrorContains(t, keeper{http01}.Keep(t.Context(), "a."+zone, []byte("no pem")), "no chain")
	keyless, err := Open(h, database(t, h.Peer(), nil), on, nil)
	require.NoError(t, err)
	t.Cleanup(func() { keyless.Close() })
	keyless.group = lostLeader{keyless.group}
	require.ErrorContains(t, keeper{keyless}.Keep(t.Context(), "a."+zone, pemOf(t)), "keeping the key")
	_, err = keyless.newest(t.Context(), "a."+zone)
	require.ErrorIs(t, err, ErrNotKept, "a chain was kept without its key")
	// The key is sealed with the keyring's help, over the network: a keep the network
	// failed there is sent again.
	keep := func(s *Store, name string) error {
		return rpctest.Sent(t, func() error { return keeper{s}.Keep(t.Context(), name, pemOf(t)) })
	}
	err = keep(http01, "b."+zone)
	require.ErrorContains(t, err, "does not name it")
	require.ErrorContains(t, err, "recording the certificate of b."+zone+" failed after its key was stored; the key was deleted, and the next order starts clean")
	leaves, err := http01.secrets.List(t.Context(), leafPrefix)
	require.NoError(t, err)
	require.Empty(t, leaves, "a chain that was not kept left its key")
	require.NoError(t, keep(http01, "a."+zone))

	// A KEY THAT CANNOT BE DELETED either is named where it is left.
	stuck, err := Open(h, database(t, h.Peer(), nil), on, nil)
	require.NoError(t, err)
	t.Cleanup(func() { stuck.Close() })
	require.NoError(t, stuck.secrets.Close())
	stuck.secrets, err = keyringclient.New(h.Peer()).Secrets(undeletable{sealed{stuck}}, Name, keyringclient.WithGenesisFallback())
	require.NoError(t, err)
	refused := keep(stuck, "b."+zone)
	require.ErrorContains(t, refused, "does not name it")
	require.ErrorIs(t, refused, errDown)
	leaves, err = stuck.secrets.List(t.Context(), leafPrefix)
	require.NoError(t, err)
	require.Len(t, leaves, 1)
	require.ErrorContains(t, refused, "recording the certificate of b."+zone+" failed after its key was stored, and deleting the key failed too, so it is left under "+leaves[0])

	// CLIENTS.
	_, err = cmclient.New(nil).Certificates(on)
	require.ErrorIs(t, err, cmclient.ErrNoHost)
	none := cmclient.New(servicetest.New(t, mn))
	_, err = none.Certificates(cfg(cmclient.CertificateConfig{ACME: acmeOn}))
	require.ErrorIs(t, err, cmclient.ErrNoZone)
	c, err := none.Certificates(on)
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	_, err = c.Challenge(t.Context(), "a."+zone, "tok")
	require.ErrorIs(t, err, cmclient.ErrNoPeers, "a client reaching no cm node answers no challenge")
	require.NotErrorIs(t, err, cmclient.ErrNoAnswer, "and it is not cm saying no")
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
		_, err := tx.Exec(t.Context(), `INSERT INTO named (name, secret, not_after, chain, kept_at) VALUES (?, ?, ?, ?, 0)`,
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
	far := f.Now().Add(time.Hour)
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
	c := f.client(t)
	served, err := rpctest.Again(t, func() (tls.Certificate, error) { return c.Certificate(t.Context(), name) })
	require.NoError(t, err)
	require.False(t, slices.Equal(block.Bytes, served.Certificate[0]), "a chain was handed out without its key")
	f.verify(t, served, name)

	// AN EXPIRED ISSUANCE GOES, with its key, once a newer one is kept.
	require.NoError(t, rpctest.Sent(t, func() error { return f.nodes[0].secrets.Set(t.Context(), leafKey, leafPrefix+"old", []byte("key")) }))
	row(t, s, name, leafPrefix+"old", far, string(chain))
	f.advance(2 * time.Hour)
	require.NoError(t, keepErr(t, s, &cmv1.Issued{Name: name, Chain: chain, Key: ref}))
	_, err = f.nodes[0].secrets.Get(t.Context(), leafPrefix+"old")
	require.ErrorIs(t, err, keyringclient.ErrNotFound, "an expired issuance's key was kept")
}
