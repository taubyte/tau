package genesis

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAGenesisYamlIsTakenOnceFromTheRoot(t *testing.T) {
	root := t.TempDir()
	none, err := Take(root)
	require.NoError(t, err)
	assert.Nil(t, none, "a root with no genesis.yaml gave one")
	none, err = Take("")
	require.NoError(t, err)
	assert.Nil(t, none)

	path := filepath.Join(root, Name)
	require.NoError(t, File{Key: "k", Secrets: map[string]map[string]string{"auth": {"admin": "pw"}}}.Write(path))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "genesis.yaml readable beyond its owner")

	f, err := Take(root)
	require.NoError(t, err)
	require.NotNil(t, f)
	assert.Equal(t, "k", f.Key)
	assert.Equal(t, map[string]string{"admin": "pw"}, f.For("auth"))
	assert.Nil(t, f.For("cm"))

	require.NoError(t, f.Remove())
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoError(t, f.Remove(), "removing what is gone already is nothing")
}

func TestAGenesisYamlWithoutAKeyIsRefused(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, Name)
	require.ErrorIs(t, File{}.Write(path), ErrNoKey)

	require.NoError(t, os.WriteFile(path, []byte("secrets: {}\n"), 0o600))
	_, err := Take(root)
	require.ErrorIs(t, err, ErrNoKey)

	require.NoError(t, os.WriteFile(path, []byte("key: [unclosed"), 0o600))
	_, err = Read(path)
	require.Error(t, err)

	require.NoError(t, os.Chmod(root, 0o500))
	t.Cleanup(func() { os.Chmod(root, 0o700) })
	f := &File{Key: "k", path: path}
	if os.Geteuid() != 0 {
		require.Error(t, f.Remove(), "a genesis.yaml that could not be removed was reported gone")
	}
}
