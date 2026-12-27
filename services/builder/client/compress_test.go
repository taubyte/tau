package client

import (
	"bytes"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// storedLog is a log as a store hands it back, telling whether it was closed.
type storedLog struct {
	*bytes.Reader
	closed bool
}

func (s *storedLog) Close() error {
	s.closed = true
	return nil
}

func TestALogIsStoredCompressedAndReadsBackWhole(t *testing.T) {
	log := bytes.Repeat([]byte("step 1 of 3: compiling the function\n"), 2000)

	compressing := Compressed(bytes.NewReader(log))
	stored, err := io.ReadAll(compressing)
	require.NoError(t, err)
	require.True(t, compressing.Ended(), "a store that read to the end stored it all")
	require.Equal(t, int64(len(stored)), compressing.Taken())
	require.Less(t, len(stored), len(log))
	require.NoError(t, compressing.Close())

	back := &storedLog{Reader: bytes.NewReader(stored)}
	read := Decompressed(back)
	got, err := io.ReadAll(read)
	require.NoError(t, err)
	require.Equal(t, log, got)
	require.NoError(t, read.Close())
	require.True(t, back.closed, "closing the log read back closes what it was read from")
}

func TestAStoreThatStopsEarlyStoredAPrefix(t *testing.T) {
	compressing := Compressed(bytes.NewReader(content(64 << 10)))
	prefix := make([]byte, 32)
	n, err := io.ReadFull(compressing, prefix)
	require.NoError(t, err)

	require.False(t, compressing.Ended())
	require.Equal(t, int64(n), compressing.Taken())
	require.NoError(t, compressing.Close(), "closing ends the compression the store left writing")
}

// content is n bytes that do not compress away.
func content(n int) []byte {
	b := make([]byte, n)
	x := uint32(2463534242)
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return b
}
