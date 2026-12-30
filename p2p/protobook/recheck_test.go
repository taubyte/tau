package protobook

import (
	"context"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	libp2p "github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/protocol/identify"
	pb "github.com/libp2p/go-libp2p/p2p/protocol/identify/pb"
	"github.com/libp2p/go-msgio/pbio"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const quiet = protocol.ID("/tau/test/protobook/quiet")

// identifier answers identify on a host in place of the host's own service: each
// answer in the parts it is told, and the next drop asks not at all.
type identifier struct {
	mu    sync.Mutex
	parts [][]protocol.ID
	drop  int
	asked atomic.Int32
}

func (i *identifier) answer(parts ...[]protocol.ID) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.parts = parts
}

func (i *identifier) dropNext(n int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.drop = n
}

func (i *identifier) serve(s network.Stream) {
	i.asked.Add(1)
	i.mu.Lock()
	parts, drop := i.parts, i.drop > 0
	if drop {
		i.drop--
	}
	i.mu.Unlock()
	if drop {
		s.Reset()
		return
	}
	defer s.Close()
	w := pbio.NewDelimitedWriter(s)
	for _, part := range parts {
		if err := w.WriteMsg(&pb.Identify{Protocols: protocol.ConvertToStrings(part)}); err != nil {
			s.Reset()
			return
		}
	}
}

// identifiedBy makes a server whose identify answers are id's and a client that
// keeps its book, not yet connected.
func identifiedBy(t *testing.T, id *identifier) (server, client host.Host, k *Keeper) {
	t.Helper()
	for _, h := range []*host.Host{&server, &client} {
		var err error
		*h, err = libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		require.NoError(t, err)
		t.Cleanup(func() { (*h).Close() })
	}
	server.SetStreamHandler(identify.ID, id.serve)
	k, err := keep(t.Context(), client, askTimeout, retryInterval)
	require.NoError(t, err)
	t.Cleanup(k.Close)
	return server, client, k
}

func dial(t *testing.T, from, to host.Host) {
	t.Helper()
	require.NoError(t, from.Connect(t.Context(), peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}))
}

func listed(h host.Host, about peer.ID, id protocol.ID) bool {
	protos, err := h.Peerstore().GetProtocols(about)
	return err == nil && slices.Contains(protos, id)
}

// servesQuietly has h serve quiet without telling its peers: the mux learns it,
// and no push goes out.
func servesQuietly(h host.Host) {
	h.Mux().AddHandler(quiet, func(protocol.ID, io.ReadWriteCloser) error { return nil })
}

func TestAProtocolNoPushToldIsFoundByAskingAgain(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID})
	server, client, _ := identifiedBy(t, id)
	dial(t, client, server)
	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 5*time.Second, 10*time.Millisecond)

	servesQuietly(server)
	id.answer([]protocol.ID{identify.ID, quiet})

	require.Eventually(t, func() bool { return listed(client, server.ID(), quiet) }, 10*time.Second, 10*time.Millisecond,
		"a protocol the peer began to serve without a push was never learnt")

	// An ask is set only once the answer before it was checked, so two more asks
	// mean an answer that named nothing new was checked.
	n := id.asked.Load()
	require.Eventually(t, func() bool { return id.asked.Load() >= n+2 }, 10*time.Second, 10*time.Millisecond,
		"a peer was not asked again after an answer that changed nothing")
	assert.True(t, listed(client, server.ID(), quiet))
}

func TestAnAskForTheMessageThatFailsIsMadeAgain(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID})
	server, client, _ := identifiedBy(t, id)
	dial(t, client, server)
	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 5*time.Second, 10*time.Millisecond)

	servesQuietly(server)
	id.dropNext(2)
	id.answer([]protocol.ID{identify.ID, quiet})

	require.Eventually(t, func() bool { return listed(client, server.ID(), quiet) }, 15*time.Second, 10*time.Millisecond,
		"an ask that failed was never made again")
	assert.GreaterOrEqual(t, id.asked.Load(), int32(4))
}

func TestAPeerIdentifyFailedOnIsConnectedAgain(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID, quiet})
	id.dropNext(2)
	server, client, _ := identifiedBy(t, id)
	servesQuietly(server)
	dial(t, client, server)

	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 10*time.Second, 10*time.Millisecond,
		"a peer identify failed on was never identified again")
	assert.GreaterOrEqual(t, id.asked.Load(), int32(3))
	assert.True(t, listed(client, server.ID(), quiet))
}

func TestAPeerThatDialledInIsConnectedAgainWhereItCameFrom(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID})
	id.dropNext(1)
	server, client, _ := identifiedBy(t, id)
	dial(t, server, client)

	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 10*time.Second, 10*time.Millisecond,
		"a peer that dialled in and that identify failed on was never identified again")
	assert.GreaterOrEqual(t, id.asked.Load(), int32(2))
}

func TestAMessageInPartsNamesEachProtocolOnce(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID})
	server, client, k := identifiedBy(t, id)
	dial(t, client, server)
	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 5*time.Second, 10*time.Millisecond)

	id.answer([]protocol.ID{identify.ID, quiet}, []protocol.ID{quiet, slow})
	said, err := k.identify(server.ID())
	require.NoError(t, err)
	assert.Equal(t, []protocol.ID{identify.ID, quiet, slow}, said)
}

func TestAMessageInMorePartsThanIdentifyTakesIsRefused(t *testing.T) {
	id := new(identifier)
	id.answer([]protocol.ID{identify.ID})
	server, client, k := identifiedBy(t, id)
	dial(t, client, server)
	require.Eventually(t, func() bool { return listed(client, server.ID(), identify.ID) }, 5*time.Second, 10*time.Millisecond)

	parts := make([][]protocol.ID, identifyParts+1)
	for i := range parts {
		parts[i] = []protocol.ID{identify.ID}
	}
	id.answer(parts...)
	said, err := k.identify(server.ID())
	assert.Error(t, err)
	assert.Empty(t, said)
}

// linked is a host every peer is connected to until gone is set, and that does
// nothing else.
type linked struct {
	host.Host
	gone atomic.Bool
}

func (h *linked) Network() network.Network { return linkedNetwork{h: h} }

type linkedNetwork struct {
	network.Network
	h *linked
}

func (n linkedNetwork) Connectedness(peer.ID) network.Connectedness {
	if n.h.gone.Load() {
		return network.NotConnected
	}
	return network.Connected
}

// rechecking is a Keeper of h with only what setting a recheck needs.
func rechecking(t *testing.T, h host.Host) *Keeper {
	k := &Keeper{
		host:    h,
		heard:   make(map[peer.ID][]protocol.ID),
		recheck: make(map[peer.ID]*recheck),
		due:     make(chan peer.ID),
	}
	k.ctx, k.cancel = context.WithCancel(t.Context())
	t.Cleanup(k.cancel)
	return k
}

func TestAPeerIsAskedAgainSoonAfterAChangeAndLessOftenWhileNothingChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := rechecking(t, new(linked))
		p := peer.ID("peer")

		waited := func(changed bool) time.Duration {
			began := time.Now()
			k.later(p, changed)
			require.Equal(t, p, <-k.due)
			return time.Since(began)
		}
		var got []time.Duration
		got = append(got, waited(true))
		for range 7 {
			got = append(got, waited(false))
		}
		got = append(got, waited(true), waited(false))
		assert.Equal(t, []time.Duration{
			recheckFirst, time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
			recheckMax, recheckMax, recheckFirst, time.Second,
		}, got)

		k.later(p, true)
		time.Sleep(recheckFirst / 2)
		k.later(p, true)
		<-k.due
		time.Sleep(recheckMax)
		select {
		case <-k.due:
			t.Fatal("a recheck set again was asked twice")
		default:
		}
	})
}

func TestAPeerThatLeftIsNotAskedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := new(linked)
		k := rechecking(t, h)
		p := peer.ID("peer")

		k.later(p, true)
		k.forget(p)
		h.gone.Store(true)
		k.heard[p] = []protocol.ID{identify.ID}
		k.later(p, false)
		time.Sleep(2 * recheckMax)
		select {
		case <-k.due:
			t.Fatal("a peer that left was asked again")
		default:
		}
		assert.Empty(t, k.recheck)
		assert.Empty(t, k.heard)
	})
}

// redialled is a host with one peer, connected, which identify told nothing of
// until identified is set. It counts each connection the Keeper makes to it again,
// and hands it to connects.
type redialled struct {
	host.Host
	identified atomic.Bool
	connected  atomic.Int32
	connects   chan struct{}
}

func (h *redialled) Network() network.Network { return redialledNetwork{} }

func (h *redialled) Peerstore() peerstore.Peerstore { return redialledBook{h: h} }

func (h *redialled) Connect(ctx context.Context, _ peer.AddrInfo) error {
	h.connected.Add(1)
	select {
	case h.connects <- struct{}{}:
	case <-ctx.Done():
	}
	return nil
}

type redialledNetwork struct{ network.Network }

func (redialledNetwork) Connectedness(peer.ID) network.Connectedness { return network.Connected }

func (redialledNetwork) ConnsToPeer(peer.ID) []network.Conn { return nil }

func (redialledNetwork) ClosePeer(peer.ID) error { return nil }

type redialledBook struct {
	peerstore.Peerstore
	h *redialled
}

func (b redialledBook) GetProtocols(peer.ID) ([]protocol.ID, error) {
	if b.h.identified.Load() {
		return []protocol.ID{identify.ID}, nil
	}
	return nil, nil
}

func (redialledBook) PeerInfo(p peer.ID) peer.AddrInfo { return peer.AddrInfo{ID: p} }

func TestAPeerIdentifyKeepsFailingOnIsConnectedAgainLessOften(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &redialled{connects: make(chan struct{})}
		k := &Keeper{host: h, timeout: askTimeout, pause: make(map[peer.ID]time.Duration)}
		k.ctx, k.cancel = context.WithCancel(t.Context())
		p := peer.ID("peer")

		var got []time.Duration
		for range 9 {
			began := time.Now()
			k.unidentified(p)
			<-h.connects
			got = append(got, time.Since(began))
		}
		assert.Equal(t, []time.Duration{
			reconnectFirst, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond,
			800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond, reconnectMax, reconnectMax,
		}, got)

		k.unidentified(p)
		h.identified.Store(true)
		time.Sleep(2 * reconnectMax)
		k.unidentified(p)
		time.Sleep(2 * reconnectMax)
		h.identified.Store(false)
		k.unidentified(p)
		k.cancel()
		k.asks.Wait()
		assert.Equal(t, int32(len(got)), h.connected.Load(),
			"connected again to a peer identified since, or after the Keeper closed")
	})
}
