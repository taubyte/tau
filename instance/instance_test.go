package instance

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/discovery"
	taupeer "github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/certificate"
	cm "github.com/taubyte/tau/services/cm/client"
	"github.com/taubyte/tau/services/gateway"
	manifests "github.com/taubyte/tau/services/manifests/client"
	placements "github.com/taubyte/tau/services/placement/client"
	"github.com/taubyte/tau/services/worker/engine"
)

func TestANodeRunsWhatItWasToldTo(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests}})

	require.Contains(t, n.Services(), service.Manifests)
	require.Nil(t, nHas.worker, "a worker it does not run is never made")
	require.Nil(t, n.Handler(), "it runs no gateway")
	require.Equal(t, []string{service.Manifests}, n.Services())
}

func TestAnEmptyServiceListIsEveryService(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{})

	require.ElementsMatch(t, handed(shipped().Descriptors()).running(), n.Services(), "and every service tau ships but build")
	require.Contains(t, n.Services(), service.Manifests)
	require.Nil(t, nHas.worker, "the worker and the gateway are made as the node starts")
	require.Nil(t, n.Handler())
	require.NoError(t, n.Start(t.Context()))
	require.NotNil(t, nHas.worker.Worker())
	require.NotNil(t, n.Handler())
}

func TestAMisspelledServiceIsRefused(t *testing.T) {
	mn := peertest.Net(t)
	_, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{"registery"}}), shipped())
	require.Error(t, err)
	require.Contains(t, err.Error(), "registery")
	require.Contains(t, err.Error(), "manifests", "and it says what this node can run")
}

// A CLOUD IS A DOMAIN, so a node named into one no resolver would ask for is
// refused, rather than started with names nothing can reach.
func TestACloudThatIsNoDomainIsRefused(t *testing.T) {
	_, err := New(mockPeer(t, peertest.Net(t)), rooted(t, Config{Cloud: "testx/sub"}), shipped())
	require.ErrorContains(t, err, `node: cloud "testx/sub": "testx/sub" is no DNS label`)
}

func TestAnInstanceIsMadeFromAPeer(t *testing.T) {
	_, err := New(nil, rooted(t, Config{}), shipped())
	require.ErrorIs(t, err, ErrNoPeer, "an instance does not mint its own identity")

	// WHAT A NODE RUNS IS WHAT ITS LIST NAMES, nothing pulled in beside it.
	n, _, _ := makeNode(t, peertest.Net(t), Config{Services: []string{service.Gateway}})
	require.Equal(t, []string{service.Gateway}, n.Services())
}

func TestWhatAServiceOpenedIsClosedWithItsNode(t *testing.T) {
	mn := peertest.Net(t)
	n, _, factory := makeNode(t, mn, Config{Services: []string{service.Auth}})
	require.NoError(t, n.Start(t.Context()))

	opened, closed := factory.counts()
	require.Equal(t, []string{service.Auth}, opened, "one database: auth's")
	require.Zero(t, closed)

	require.NoError(t, n.Close())
	_, closed = factory.counts()
	require.Equal(t, 1, closed)

	require.NoError(t, n.Close(), "close is idempotent")
}

// A WORKER OPENS NO DATABASE AS IT STARTS: what a resource runs is manifests',
// asked over the network.
func TestAWorkerOpensNothingAsItStarts(t *testing.T) {
	mn := peertest.Net(t)
	n, _, factory := makeNode(t, mn, Config{Services: []string{service.Worker}})
	require.NoError(t, n.Start(t.Context()))
	opened, _ := factory.counts()
	require.Empty(t, opened)
}

func TestAHalfStartedNodeClosesWhatItMade(t *testing.T) {
	mn := peertest.Net(t)
	// A cloud issuing certificates with no zone: the gateway fails at its start,
	// after auth has opened a database.
	acme := cm.Config{Certificate: cm.CertificateConfig{ACME: certificate.ACME{Enabled: true}}}
	n, _, factory := makeNode(t, mn, Config{Services: []string{service.Auth, service.Gateway}, Sections: map[string]any{service.CM: acme}})
	require.ErrorIs(t, n.Start(t.Context()), cm.ErrNoZone)

	opened, _ := factory.counts()
	require.Contains(t, opened, service.Auth, "auth got as far as opening one")
	require.NoError(t, n.Close())
	_, closed := factory.counts()
	require.Positive(t, closed, "and it was closed with the node the gateway failed")
}

func TestStartIsOnce(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{})

	require.NoError(t, n.Start(t.Context()))
	require.Error(t, n.Start(t.Context()), "a second listener is an error, not a leak")
	require.NoError(t, n.Close())
}

// A node is found by what it runs: discovery names it for each protocol it serves,
// and for nothing else.
func TestANodeIsFoundByWhatItRuns(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.Worker}})
	require.NoError(t, n.Start(t.Context()))
	require.NotEmpty(t, taupeer.ClientAddresses(n.Host()), "a node nothing can dial is not routable")

	for _, id := range []protocol.ID{manifests.Protocol, engine.Protocol} {
		found(t, n, id)
	}
	require.NotContains(t, discovery.Find(n.Node, placements.Protocol).Known(), n.ID(), "it does not run placement")
}

func TestAWorkerAdvertisesWhatItHolds(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{})
	require.NoError(t, n.Start(t.Context()))

	// Publish and resolve through this node's own manifests, which loads the
	// project into the worker's cache.
	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)

	_, err = nHas.worker.Worker().Resolve(t.Context(), workerTarget())
	require.NoError(t, err)

	// TO PLACEMENT, which is what routes a request for the deployment to it.
	advice := placements.New(n.Node)
	t.Cleanup(func() { advice.Close() })
	require.Eventually(t, func() bool {
		cs, err := advice.Advise(t.Context(), engine.Descriptor.Name, placements.Deployment("shop", "prod"))
		return err == nil && len(cs) > 0 && cs[0].Holds && cs[0].Peer == n.ID()
	}, 20*time.Second, 20*time.Millisecond, "placement never heard the worker holds the deployment")
}

func TestALocalRegisterNeedsNoStream(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Manifests, service.Worker}})
	require.NoError(t, n.Start(t.Context()))

	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1, Compiled: compiled(t),
	})
	require.NoError(t, err)

	spec, err := nHas.worker.Worker().Resolve(t.Context(), workerTarget())
	require.NoError(t, err)
	// A HOST CANNOT DIAL ITSELF, so a resolve that answers was read from manifests
	// beside the worker, with no stream.
	require.Equal(t, "oci", spec.Runtime)
}

func TestANodeWithNoRegisterSaysSo(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{Services: []string{service.Worker}})
	require.NoError(t, n.Start(t.Context()))

	_, err := nHas.worker.Worker().Resolve(t.Context(), workerTarget())
	require.ErrorIs(t, err, service.ErrNoneRuns)
	require.ErrorContains(t, err, "manifests")
}

func TestANodeThatFindsNoRegister(t *testing.T) {
	mn := peertest.Net(t)
	handed := ships()
	n, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Worker}}), handed)
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.NoError(t, n.Start(t.Context()))

	_, err = handed.worker.Worker().Resolve(t.Context(), workerTarget())
	require.ErrorIs(t, err, service.ErrNoneRuns)
	require.Contains(t, err.Error(), string(manifests.Protocol))
}

func TestTheGatewayIsServedByTheCaller(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{})
	require.NoError(t, n.Start(t.Context()))

	handler := n.Handler()
	require.NotNil(t, handler)

	// A name nobody claimed is a 404 and says nothing about anybody's project.
	r := httptest.NewRequest(http.MethodGet, "http://nobody.example.com/", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	require.Equal(t, http.StatusNotFound, w.Code)
	require.NotContains(t, w.Body.String(), "shop")
}

func TestAWholeRequestPathOnOneNode(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _, nHas := makeNodeHas(t, mn, Config{})
	require.NoError(t, n.Start(t.Context()))

	_, err := nHas.manifests.Local().Publish(t.Context(), manifests.Publication{
		Project: "shop", Environment: "prod", Revision: 1,
		Compiled: compiled(t), Hosts: []string{"shop.example.com"},
	})
	require.NoError(t, err)

	// A 503 is sent again, as a client sends it: until the node's worker has reported
	// to placement, nothing is placed to run the request.
	var w *httptest.ResponseRecorder
	require.Eventually(t, func() bool {
		r := httptest.NewRequest(http.MethodGet, "http://shop.example.com/", nil)
		r.RemoteAddr = "203.0.113.7:51000"
		w = httptest.NewRecorder()
		n.Handler().ServeHTTP(w, r)
		return w.Code != http.StatusServiceUnavailable
	}, 30*time.Second, 50*time.Millisecond, "nothing was ever placed to run the request")

	// THE TIER IS WHERE IT STOPS, and that is the honest boundary: this test's
	// tier starts nothing, so a 502 here means the host table, manifests,
	// the compiled project, the route and the placement all answered.
	require.Equal(t, http.StatusBadGateway, w.Code)
	require.NotContains(t, w.Body.String(), "shop", "and it says nothing about the deployment")
}

func TestADatabaseThatWillNotOpen(t *testing.T) {
	mn := peertest.Net(t)
	n, err := New(mockPeer(t, mn), rooted(t, Config{Services: []string{service.Auth}}), shipped(), withKVDB(&memFactory{err: errors.New("the disk is full")}))
	require.NoError(t, err)
	t.Cleanup(func() { n.Close() })
	require.ErrorContains(t, n.Start(t.Context()), "disk is full")
}

func TestANodeServesHandshakesOnlyWithAFront(t *testing.T) {
	mn := peertest.Net(t)
	bare, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests}})
	require.NotContains(t, bare.Services(), service.Database, "a service the node does not run is not reached")
	require.Nil(t, bare.TLSConfig(), "no gateway, nothing to answer a handshake with")

	full, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.CM, service.Keyring, service.Database, service.Gateway}})
	require.NoError(t, full.Start(t.Context()))
	require.Contains(t, full.Services(), service.Database)
	tlsConfig := full.TLSConfig()
	require.NotNil(t, tlsConfig)
	require.NotNil(t, tlsConfig.GetCertificate)
	require.Equal(t, uint16(tls.VersionTLS12), tlsConfig.MinVersion)
}

func TestANodeWithNoRegisterReadsNoneOfItsAnswers(t *testing.T) {
	mn := peertest.Net(t)
	ctx := t.Context()
	without, _, _ := makeNode(t, mn, Config{Services: []string{service.Keyring}})
	require.NoError(t, without.Start(ctx))
	s := manifests.New(without.HostOf("").Peer()).Views("")
	t.Cleanup(func() { s.Close() })
	_, err := s.Object(ctx, manifests.ObjectID("x"))
	require.ErrorIs(t, err, service.ErrNoneRuns)
	_, _, err = s.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(t, err, service.ErrNoneRuns)
}

func TestAGatewayServedOverTLSSaysSoInItsSection(t *testing.T) {
	mn := peertest.Net(t)
	n, _, _ := makeNode(t, mn, Config{Services: []string{service.Manifests, service.Gateway}, Sections: map[string]any{service.Gateway: gateway.Config{TLS: true}}})
	require.NoError(t, n.Start(t.Context()))
	require.NotNil(t, n.TLSConfig())
}

// found waits until n's discovery names n itself for id: what any node serving id
// is found by.
func found(t *testing.T, n *Instance, id protocol.ID) {
	t.Helper()
	require.Eventually(t, func() bool {
		return slices.Contains(discovery.Find(n.Node, id).Known(), n.ID())
	}, 20*time.Second, 20*time.Millisecond, "nothing found %s served here", id)
}
