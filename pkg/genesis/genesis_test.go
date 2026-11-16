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

// Once a node has booted, a genesis.yaml put in its root is removed unread.
func TestAGenesisYamlAfterTheFirstBootIsRemovedUnread(t *testing.T) {
	require.NoError(t, Boot(""))
	root := filepath.Join(t.TempDir(), "node")
	require.NoError(t, Boot(root), "a root not made yet")
	none, err := Take(root)
	require.NoError(t, err)
	assert.Nil(t, none, "a booted node with no genesis.yaml gave one")

	path := filepath.Join(root, Name)
	require.NoError(t, File{Key: "k"}.Write(path))
	late, err := Take(root)
	require.ErrorIs(t, err, ErrBooted)
	assert.Nil(t, late)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist, "a genesis.yaml after the first boot stayed")

	if os.Geteuid() != 0 {
		require.NoError(t, File{Key: "k"}.Write(path))
		require.NoError(t, os.Chmod(root, 0o500))
		t.Cleanup(func() { os.Chmod(root, 0o700) })
		_, err = Take(root)
		require.Error(t, err, "a genesis.yaml that could not be removed was reported gone")
		require.NotErrorIs(t, err, ErrBooted)

		require.NoError(t, os.Chmod(root, 0o000))
		_, err = Take(root)
		require.Error(t, err, "a root that cannot be read was taken as a first boot")
	}
}

func TestAGenesisYamlIsAllKeptOnceEveryPartHeldIs(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, File{Key: "k", Secrets: map[string]map[string]string{"auth": {"admin": "pw"}, "cm": {"x": "y"}}}.Write(filepath.Join(root, Name)))
	f, err := Take(root)
	require.NoError(t, err)

	auth, authHeld := f.Hold("auth")
	assert.Equal(t, map[string]string{"admin": "pw"}, auth)
	_, cmHeld := f.Hold("cm")
	kept := f.AllKept()

	authHeld.Kept()
	authHeld.Kept()
	select {
	case <-kept:
		t.Fatal("kept with a part still held, or one part counted twice")
	default:
	}
	cmHeld.Kept()
	<-kept
	<-f.AllKept()
}

func TestAFileNothingHoldsIsAllKeptAtOnce(t *testing.T) {
	<-(&File{Key: "k"}).AllKept()
	f := &File{Key: "k"}
	_, held := f.Hold("auth")
	held.Kept()
	<-f.AllKept()

	root := t.TempDir()
	require.NoError(t, File{Key: "k"}.Write(filepath.Join(root, Name)))
	taken, err := Take(root)
	require.NoError(t, err)
	<-taken.AllKept()
}
