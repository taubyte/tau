// Package fsystest holds what every fsys.FS must do, for each implementation's tests.
package fsystest

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"gotest.tools/v3/assert"
)

// Run holds a fresh, empty filesystem from fresh to every rule.
func Run(t *testing.T, fresh func(t *testing.T) fsys.FS) {
	t.Run("a written file reads back, its parents made", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/a/b/c.yaml", []byte("x: 1"), 0o644))
		data, err := f.ReadFile("a/b/c.yaml")
		assert.NilError(t, err)
		assert.Equal(t, string(data), "x: 1")
		isDir, err := fsys.IsDir(f, "/a/b")
		assert.NilError(t, err)
		assert.Assert(t, isDir)
		info, err := f.Stat("/a/b/c.yaml")
		assert.NilError(t, err)
		assert.Equal(t, info.Size(), int64(4))
		assert.Equal(t, info.Name(), "c.yaml")
	})

	t.Run("a missing file is fs.ErrNotExist", func(t *testing.T) {
		f := fresh(t)
		_, err := f.ReadFile("/nope")
		assert.Assert(t, errors.Is(err, fs.ErrNotExist), err)
		_, err = f.Stat("/nope")
		assert.Assert(t, errors.Is(err, fs.ErrNotExist), err)
		_, err = f.ReadDir("/nope")
		assert.Assert(t, errors.Is(err, fs.ErrNotExist), err)
		exists, err := fsys.Exists(f, "/nope")
		assert.NilError(t, err)
		assert.Assert(t, !exists)
	})

	t.Run("a directory lists its entries by name", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/d/b", nil, 0o644))
		assert.NilError(t, f.WriteFile("/d/a", nil, 0o644))
		assert.NilError(t, f.MkdirAll("/d/c/deep", 0o755))
		entries, err := f.ReadDir("/d")
		assert.NilError(t, err)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		assert.DeepEqual(t, names, []string{"a", "b", "c"})
		assert.Assert(t, entries[2].IsDir())
	})

	t.Run("append adds to the end, creating the file", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.Append("/log", []byte("a")))
		assert.NilError(t, f.Append("/log", []byte("b")))
		data, err := f.ReadFile("/log")
		assert.NilError(t, err)
		assert.Equal(t, string(data), "ab")
	})

	t.Run("mkdir needs its parent and refuses what is there", func(t *testing.T) {
		f := fresh(t)
		assert.Assert(t, f.Mkdir("/x/y", 0o755) != nil)
		assert.NilError(t, f.Mkdir("/x", 0o755))
		assert.Assert(t, f.Mkdir("/x", 0o755) != nil)
		assert.NilError(t, f.MkdirAll("/x", 0o755))
	})

	t.Run("remove takes a file or an empty directory", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/r/f", nil, 0o644))
		assert.Assert(t, f.Remove("/missing") != nil)
		assert.NilError(t, f.Remove("/r/f"))
		assert.NilError(t, f.Remove("/r"))
		exists, err := fsys.Exists(f, "/r")
		assert.NilError(t, err)
		assert.Assert(t, !exists)
	})

	t.Run("remove all takes a tree, and nothing is no error", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/t/a/b", nil, 0o644))
		assert.NilError(t, f.RemoveAll("/t"))
		assert.NilError(t, f.RemoveAll("/t"))
		exists, err := fsys.Exists(f, "/t/a/b")
		assert.NilError(t, err)
		assert.Assert(t, !exists)
	})

	t.Run("rename moves a file and a tree", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/m/one", []byte("1"), 0o644))
		assert.NilError(t, f.Rename("/m/one", "/m/two"))
		data, err := f.ReadFile("/m/two")
		assert.NilError(t, err)
		assert.Equal(t, string(data), "1")
		assert.NilError(t, f.WriteFile("/src/deep/f", []byte("2"), 0o644))
		assert.NilError(t, f.Rename("/src", "/dst"))
		data, err = f.ReadFile("/dst/deep/f")
		assert.NilError(t, err)
		assert.Equal(t, string(data), "2")
		exists, err := fsys.Exists(f, "/src")
		assert.NilError(t, err)
		assert.Assert(t, !exists)
	})

	t.Run("walk visits every path, directories first", func(t *testing.T) {
		f := fresh(t)
		assert.NilError(t, f.WriteFile("/w/b/x", nil, 0o644))
		assert.NilError(t, f.WriteFile("/w/a", nil, 0o644))
		var seen []string
		assert.NilError(t, fsys.Walk(f, "/w", func(name string, _ fs.FileInfo, err error) error {
			seen = append(seen, name)
			return err
		}))
		assert.DeepEqual(t, seen, []string{"/w", "/w/a", "/w/b", "/w/b/x"})
	})
}
