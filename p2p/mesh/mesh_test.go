package mesh

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	peercore "github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/p2p/keypair"
	"github.com/taubyte/tau/p2p/peer"
)

// A MESH IS NAMED BY ONE DNS LABEL, since the cloud it makes is named by it and a
// cloud's name is a domain: a subtest's name and a long test's are made one, and
// two names stay two.
func TestAMeshIsNamedByOneDNSLabel(t *testing.T) {
	require.Equal(t, "testacommit", labelOf("TestACommit"))
	require.Empty(t, labelOf(""))

	long := "TestEveryCorpusProjectRunsWithEachServiceOnItsOwnNode-with-proxy-raw"
	sub := "TestEveryCorpusProjectRunsWithEachServiceOnItsOwnNode/with/proxy/raw"
	other := "TestEveryCorpusProjectRunsWithEachServiceOnItsOwnNode-with-proxy-authorizer"
	for _, name := range []string{long, sub, other, "TestX/a_b#01", "/", "-a-"} {
		label := labelOf(name)
		require.True(t, service.IsLabel(label), "%s gave %q", name, label)
		require.Equal(t, label, labelOf(name), "the same name, the same label")
	}
	require.Equal(t, "testx-a-b-01-", labelOf("TestX/a_b#01")[:13])
	require.True(t, strings.HasPrefix(labelOf(long), "testeverycorpusprojectrunswitheachserviceonitsownnode-"))
	require.NotEqual(t, labelOf(long), labelOf(sub))
	require.NotEqual(t, labelOf(long), labelOf(other), "cut to one prefix, still two")
	require.Len(t, labelOf("/"), 8, "nothing kept but the hash")

	m, err := New(t.Context(), sub)
	require.NoError(t, err)
	defer m.Close()
	require.Equal(t, labelOf(sub), m.Name())
}

func TestAMeshAdmitsOnlyItsOwn(t *testing.T) {
	a, err := New(t.Context(), "A")
	require.NoError(t, err)
	defer a.Close()
	b, err := New(t.Context(), "b")
	require.NoError(t, err)
	defer b.Close()
	require.Equal(t, "a", a.Name())
	require.NotNil(t, a.CA())

	first, err := a.Add(nil)
	require.NoError(t, err)
	second, err := a.Add(func(peer.Node) error { return nil })
	require.NoError(t, err)
	require.Equal(t, network.Connected, second.Host().Network().Connectedness(first.ID()))
	require.Len(t, a.Peers(), 2)

	stranger, err := b.Add(nil)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Error(t, stranger.Host().Connect(ctx, peercore.AddrInfo{ID: first.ID(), Addrs: first.Host().Addrs()}))

	_, err = a.Credentials([]byte("not a key"))
	require.Error(t, err)
	creds, err := a.Credentials(keypair.NewRaw())
	require.NoError(t, err)
	require.Equal(t, "a", creds.Cloud)

	require.DirExists(t, a.Root())
	require.NoError(t, a.Context().Err())

	closed := make(chan struct{})
	a.OnClose(closer(func() error { close(closed); return nil }))
	_, err = a.Add(func(peer.Node) error { return context.Canceled })
	require.ErrorIs(t, err, context.Canceled)
	a.Close()
	<-closed
	require.Error(t, a.Context().Err())
	require.NoDirExists(t, a.Root())
}

type closer func() error

func (c closer) Close() error { return c() }

func TestAGuestIsMeshedAndIsNoneOfThePeers(t *testing.T) {
	m, err := New(t.Context(), "guests")
	require.NoError(t, err)
	meshPeer, err := m.Add(nil)
	require.NoError(t, err)

	guest, err := m.Guest()
	require.NoError(t, err)
	require.Equal(t, network.Connected, guest.Host().Network().Connectedness(meshPeer.ID()), "a guest reaches what runs here")
	require.Len(t, m.Peers(), 1, "and is not one of the peers what runs here is on")

	m.Close()
	require.Empty(t, m.Peers())
	require.NotEqual(t, network.Connected, guest.Host().Network().Connectedness(meshPeer.ID()), "a guest closes with the mesh")
}
