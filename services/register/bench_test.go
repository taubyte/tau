package register

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/pkg/protocolcache"
	pkgregister "github.com/taubyte/tau/pkg/register"
)

func BenchmarkAKeptAnswer(b *testing.B) {
	mn := peertest.Net(b)
	registers, _, reader := connected(b, mn, 1)
	v := viewsOn(reader, ids(reader, registers), protocolcache.DefaultWatcherLimits, watchedOnly)
	b.Cleanup(func() { v.Close() })
	require.Eventually(b, func() bool { return v.w.Live() == 1 }, 30*time.Second, 10*time.Millisecond)
	ctx := context.Background()
	_, _, err := v.ResolveHost(ctx, "shop.example.com")
	require.ErrorIs(b, err, pkgregister.ErrNoHost)

	b.Run("serial", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v.ResolveHost(ctx, "shop.example.com")
		}
	})
	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				v.ResolveHost(ctx, "shop.example.com")
			}
		})
	})
}

func BenchmarkABoundRead(b *testing.B) {
	h := newHarness(b, pkgregister.NewMemStore())
	s := h.Service
	_, err := s.reg.Publish(context.Background(), pkgregister.Publication{Project: "shop", Environment: "prod", Revision: 1, Compiled: []byte("x"), Hosts: []string{"shop.example.com"}})
	require.NoError(b, err)
	session := watch(b, h)
	ctx := context.Background()
	read := func(r *pkgregister.Register) (string, error) {
		p, _, err := r.ResolveHost(ctx, "shop.example.com")
		return p, err
	}

	b.Run("unbound", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			boundRead(s, http.Header{}, read)
		}
	})
	b.Run("bound", func(b *testing.B) {
		header := http.Header{}
		header.Set(protocolcache.SessionHeader, session.id)
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			header.Set(protocolcache.EntryHeader, strconv.Itoa(i%1024))
			boundRead(s, header, read)
			i++
		}
	})
}
