package volume

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/containers/reserve"
)

type nowhere struct{}

func (nowhere) Recorded(context.Context, string) (string, bool, error) {
	return "", false, os.ErrNotExist
}
func (nowhere) Record(context.Context, string, string) error { return os.ErrNotExist }

type quiet struct{}

func (quiet) Infof(string, ...any) {}
func (quiet) Warnf(string, ...any) {}

func TestANodesRestoresKeepItsReserveAndSyncThroughTheFile(t *testing.T) {
	v, err := New(t.TempDir(), nil, nowhere{}, quiet{})
	require.NoError(t, err)
	require.Equal(t, reserve.Default, v.floor)

	file, err := os.Create(filepath.Join(t.TempDir(), "file"))
	require.NoError(t, err)
	require.NoError(t, v.sync(file))
	require.NoError(t, file.Close())
	require.ErrorIs(t, v.sync(file), os.ErrClosed)
}
