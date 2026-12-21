package uploads

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

var recipe = strings.Repeat("b", 64)

func bundleOf(t *testing.T, product string) *bytes.Buffer {
	t.Helper()
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "project.yaml"), []byte("id: x"), 0o644))
	out := filepath.Join(t.TempDir(), "product")
	require.NoError(t, os.WriteFile(out, []byte(product), 0o644))
	var b bytes.Buffer
	require.NoError(t, PackBundle(&b, tree, []string{"project.yaml"}, map[string]string{recipe: out}))
	return &b
}

func open(t *testing.T) *Dir {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "uploads"))
	require.NoError(t, err)
	return d
}

func TestAnUploadIsACommitOfItsRepositoryHoldingItsTreeAndProducts(t *testing.T) {
	d := open(t)
	commit, err := d.Put("git.example/acme/shop", "refs/heads/main", bundleOf(t, "the developer's"))
	require.NoError(t, err)
	require.Len(t, commit, 40)

	repository, ok := d.Held(commit)
	require.True(t, ok)
	require.Equal(t, "git.example/acme/shop", repository)
	require.FileExists(t, filepath.Join(d.Tree(commit), "project.yaml"))
	of, ok := d.Of(d.Tree(commit))
	require.True(t, ok)
	require.Equal(t, commit, of)
	product, ok := d.Product(commit, recipe)
	require.True(t, ok)
	product.Close()
	_, ok = d.Product(commit, strings.Repeat("c", 64))
	require.False(t, ok)
}

func TestTwoUploadsOfOneBuildAreOneCommit(t *testing.T) {
	d := open(t)
	var raw bytes.Buffer
	_, err := raw.ReadFrom(bundleOf(t, "same"))
	require.NoError(t, err)

	var wg sync.WaitGroup
	commits := make([]string, 8)
	errs := make([]error, 8)
	for i := range commits {
		wg.Go(func() {
			commits[i], errs[i] = d.Put("git.example/acme/shop", "refs/heads/main", bytes.NewReader(raw.Bytes()))
		})
	}
	wg.Wait()
	for i := range commits {
		require.NoError(t, errs[i])
		require.Equal(t, commits[0], commits[i])
	}
	entries, err := os.ReadDir(d.root)
	require.NoError(t, err)
	require.Len(t, entries, 1, "one commit kept, no staged copy left")
}

func TestABundleThatIsNotOneIsNoCommit(t *testing.T) {
	d := open(t)

	_, err := d.Put("git.example/acme/shop", "refs/heads/main", strings.NewReader("not a bundle"))
	require.ErrorIs(t, err, ErrBadBundle)
	entries, err := os.ReadDir(d.root)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing of it is kept")
}

// An upload that cannot be kept is no commit: a directory gone from under it, or
// its commit's name taken by something that is no upload.
func TestAnUploadThatCannotBeKeptIsNoCommit(t *testing.T) {
	bundle := bundleOf(t, "built").Bytes()
	sum := sha1.Sum(bundle)
	commit := hex.EncodeToString(sum[:])

	taken := open(t)
	require.NoError(t, os.MkdirAll(filepath.Join(taken.root, commit, "something"), 0o700))
	_, err := taken.Put("git.example/acme/shop", "refs/heads/main", bytes.NewReader(bundle))
	require.Error(t, err, "a commit's name held by no upload is not taken over")

	gone := open(t)
	require.NoError(t, os.RemoveAll(gone.root))
	_, err = gone.Put("git.example/acme/shop", "refs/heads/main", bytes.NewReader(bundle))
	require.Error(t, err)
}

func TestWhatIsNotAnUploadIsNotReadAsOne(t *testing.T) {
	d := open(t)
	for _, commit := range []string{"", "../../etc", strings.Repeat("g", 40), strings.Repeat("1", 40)} {
		_, ok := d.Held(commit)
		require.False(t, ok, commit)
	}
	for _, dir := range []string{"/elsewhere", d.root, filepath.Join(d.root, strings.Repeat("1", 40), "tree"), filepath.Join(d.root, "x", "tree")} {
		_, ok := d.Of(dir)
		require.False(t, ok, dir)
	}
	_, ok := d.Product(strings.Repeat("1", 40), "../../x")
	require.False(t, ok)

	// A manifest that does not decode is no upload.
	commit := strings.Repeat("a", 40)
	require.NoError(t, os.MkdirAll(filepath.Join(d.root, commit), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(d.root, commit, manifestFile), []byte("{"), 0o600))
	_, ok = d.Held(commit)
	require.False(t, ok)
}

func TestOpenNeedsADirectoryItCanMake(t *testing.T) {
	_, err := Open("")
	require.Error(t, err)

	file := filepath.Join(t.TempDir(), "a file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	_, err = Open(filepath.Join(file, "below"))
	require.Error(t, err)
}
