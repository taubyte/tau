package bridge

import (
	"context"
	"crypto/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"

	"github.com/taubyte/tau/tools/taucorder/internal/fixture"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("never:", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestNodesAndPick(t *testing.T) {
	ctx := context.Background()
	me := fixture.Host(t)
	a, b, c := fixture.Host(t), fixture.Host(t), fixture.Host(t)
	cloud := fixture.NewCloud()
	id := fixture.Serve(t, a, cloud.Manifests)
	fixture.Serve(t, a, cloud.Auth)
	fixture.Serve(t, b, cloud.Manifests)

	br, err := New(ctx, me, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()

	// c speaks no tau protocol, so it is no node of the fleet.
	fixture.Connect(t, me, a)
	fixture.Connect(t, me, b)
	fixture.Connect(t, me, c)

	eventually(t, "a and b identified", func() bool { return len(br.Nodes()) == 2 })
	for _, n := range br.Nodes() {
		switch n.Peer {
		case a.ID():
			if !slices.Equal(n.Serving, []protocol.ID{"/tau/auth/v1", id}) {
				t.Fatalf("a serves %v", n.Serving)
			}
			if !slices.Contains(n.Addresses, "127.0.0.1") {
				t.Fatalf("a is reached at %v", n.Addresses)
			}
		case b.ID():
			if !slices.Equal(n.Serving, []protocol.ID{id}) {
				t.Fatalf("b serves %v", n.Serving)
			}
		default:
			t.Fatalf("%s is no node of the fleet", n.Peer)
		}
	}

	eventually(t, "both speak manifests", func() bool {
		got, err := br.Pick(ctx, id)
		return err == nil && len(got) == 2
	})
	if !br.Speaks(a.ID(), id) || br.Speaks(a.ID(), "/nope") {
		t.Fatal("Speaks")
	}

	br.Failed(id, b.ID())
	got, _ := br.Pick(ctx, id)
	for _, p := range got {
		if p == b.ID() {
			t.Fatal("a failed peer was picked again")
		}
	}
	if br.Host() != me {
		t.Fatal("Host")
	}
}

func TestPickTimesOut(t *testing.T) {
	me := fixture.Host(t)
	br, err := New(context.Background(), me, nil, WithPickWait(200*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer br.Close()
	if _, err := br.Pick(context.Background(), "/tau/nobody/v2"); err == nil {
		t.Fatal("picked from nobody")
	}
	if _, err := br.Pick(context.Background(), ""); err == nil {
		t.Fatal("picked an empty protocol")
	}
	br.Failed("", me.ID()) // no discovery for an empty protocol: ignored
}

func TestNewRefuses(t *testing.T) {
	if _, err := New(context.Background(), nil, nil); err == nil {
		t.Fatal("no host")
	}
}

func TestJoinRefuses(t *testing.T) {
	if _, err := Join(context.Background(), Config{}); err == nil {
		t.Fatal("joined without a certificate")
	}
	admitted := Config{Key: []byte("k"), CA: []byte("c"), Certificate: []byte("c")}
	if _, err := Join(context.Background(), admitted); err == nil {
		t.Fatal("joined without bootstrap")
	}
	admitted.Bootstrap = []peer.AddrInfo{{}}
	if _, err := Join(context.Background(), admitted); err == nil || !strings.Contains(err.Error(), "key") {
		t.Fatal("joined with a key that is not one", err)
	}
	raw, err := crypto.MarshalPrivateKey(mustKey(t))
	if err != nil {
		t.Fatal(err)
	}
	admitted.Key = raw
	if _, err := Join(context.Background(), admitted); err == nil || !strings.Contains(err.Error(), "ca") {
		t.Fatal("joined with a CA that is not one", err)
	}
}

func mustKey(t *testing.T) crypto.PrivKey {
	t.Helper()
	k, _, err := crypto.GenerateEd25519Key(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}
