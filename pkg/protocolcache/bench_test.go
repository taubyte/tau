package protocolcache

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func BenchmarkAChangeAgainstManyBindings(b *testing.B) {
	srv := NewServer(Limits{Entries: 1 << 20, Beat: time.Hour, Flush: time.Millisecond, Batch: 1024, Queue: 1 << 14}, nil)
	b.Cleanup(srv.Close)
	s := srv.open()
	for i := range 10_000 {
		require.True(b, srv.bind(s, uint64(i), Depends{
			Keys:     []string{"h/s" + strconv.Itoa(i) + ".example.com"},
			Prefixes: []string{"m/p" + strconv.Itoa(i%100) + "/prod/"},
		}))
	}
	b.ReportAllocs()
	for b.Loop() {
		srv.fire("h/nobody.example.com")
		srv.fire("m/other/prod/00000000000000000001/x")
	}
}
