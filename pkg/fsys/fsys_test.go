package fsys_test

import (
	"errors"
	"io/fs"
	"testing"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/fsys/fsystest"
	"gotest.tools/v3/assert"
)

func TestMem(t *testing.T) {
	fsystest.Run(t, func(*testing.T) fsys.FS { return fsys.NewMem() })
}

func TestDir(t *testing.T) {
	fsystest.Run(t, func(t *testing.T) fsys.FS { return fsys.Dir(t.TempDir()) })
}

func TestSub(t *testing.T) {
	fsystest.Run(t, func(*testing.T) fsys.FS {
		base := fsys.NewMem()
		assert.NilError(t, base.MkdirAll("/under", 0o755))
		return fsys.Sub(base, "/under")
	})
}

func TestCoW(t *testing.T) {
	fsystest.Run(t, func(*testing.T) fsys.FS { return fsys.NewCoW(fsys.NewMem()) })
}

func TestASubReachesNothingAboveIt(t *testing.T) {
	base := fsys.NewMem()
	assert.NilError(t, base.WriteFile("/secret", []byte("s"), 0o644))
	for _, dir := range []string{"/jail", "/"} {
		sub := fsys.Sub(base, dir)
		_, err := sub.ReadFile("../secret")
		assert.Assert(t, errors.Is(err, fs.ErrPermission), err)
		_, err = sub.Stat("a/../../secret")
		assert.Assert(t, errors.Is(err, fs.ErrPermission), err)
		_, err = sub.ReadDir("..")
		assert.Assert(t, errors.Is(err, fs.ErrPermission), err)
		for _, write := range []error{
			sub.WriteFile("../x", nil, 0o644), sub.Append("../x", nil), sub.Mkdir("../x", 0o755),
			sub.MkdirAll("../x", 0o755), sub.Remove("../secret"), sub.RemoveAll("../secret"),
			sub.Rename("../secret", "y"), sub.Rename("y", "../secret"),
		} {
			assert.Assert(t, errors.Is(write, fs.ErrPermission), write)
		}
	}
	body, err := fsys.Sub(base, "/").ReadFile("/a/../secret")
	assert.NilError(t, err)
	assert.Equal(t, string(body), "s")
}

func TestReadOnlyRefusesEveryWrite(t *testing.T) {
	base := fsys.NewMem()
	assert.NilError(t, base.WriteFile("/f", []byte("x"), 0o644))
	ro := fsys.ReadOnly(base)
	data, err := ro.ReadFile("/f")
	assert.NilError(t, err)
	assert.Equal(t, string(data), "x")
	_, err = ro.Stat("/f")
	assert.NilError(t, err)
	_, err = ro.ReadDir("/")
	assert.NilError(t, err)
	for _, write := range []error{
		ro.WriteFile("/g", nil, 0o644), ro.Append("/f", nil), ro.Mkdir("/d", 0o755), ro.MkdirAll("/d", 0o755),
		ro.Remove("/f"), ro.RemoveAll("/f"), ro.Rename("/f", "/g"),
	} {
		assert.Assert(t, errors.Is(write, fs.ErrPermission), write)
	}
}

func TestACoWNeverWritesItsBase(t *testing.T) {
	base := fsys.NewMem()
	assert.NilError(t, base.WriteFile("/keep", []byte("base"), 0o644))
	assert.NilError(t, base.WriteFile("/gone", []byte("base"), 0o644))
	assert.NilError(t, base.WriteFile("/log", []byte("a"), 0o644))
	cow := fsys.NewCoW(base)

	assert.NilError(t, cow.WriteFile("/keep", []byte("layer"), 0o644))
	assert.NilError(t, cow.Remove("/gone"))
	assert.NilError(t, cow.Append("/log", []byte("b")))

	data, err := cow.ReadFile("/keep")
	assert.NilError(t, err)
	assert.Equal(t, string(data), "layer")
	_, err = cow.ReadFile("/gone")
	assert.Assert(t, errors.Is(err, fs.ErrNotExist), err)
	data, err = cow.ReadFile("/log")
	assert.NilError(t, err)
	assert.Equal(t, string(data), "ab", "an append continues what the base held")

	for name, want := range map[string]string{"/keep": "base", "/gone": "base", "/log": "a"} {
		data, err := base.ReadFile(name)
		assert.NilError(t, err)
		assert.Equal(t, string(data), want, name)
	}

	entries, err := cow.ReadDir("/")
	assert.NilError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.DeepEqual(t, names, []string{"keep", "log"})

	written, deleted := cow.Changed()
	assert.DeepEqual(t, written, []string{"/keep", "/log"})
	assert.DeepEqual(t, deleted, []string{"/gone"})

	assert.NilError(t, cow.WriteFile("/gone", []byte("again"), 0o644))
	_, deleted = cow.Changed()
	assert.Equal(t, len(deleted), 0, "writing a deleted path brings it back")
}

func TestACoWRemovesATreeOnlyItsBaseHolds(t *testing.T) {
	base := fsys.NewMem()
	assert.NilError(t, base.WriteFile("/dir/a", nil, 0o644))
	cow := fsys.NewCoW(base)
	assert.NilError(t, cow.RemoveAll("/dir"))
	assert.NilError(t, cow.RemoveAll("/dir"))
	exists, err := fsys.Exists(cow, "/dir/a")
	assert.NilError(t, err)
	assert.Assert(t, !exists)
	_, err = cow.ReadDir("/dir")
	assert.Assert(t, errors.Is(err, fs.ErrNotExist), err)
	assert.Assert(t, cow.Rename("/a", "/a/b") != nil, "a tree is never moved into itself")
	assert.NilError(t, cow.Rename("/x", "/x"))
}

func TestWalkSkipsADirectory(t *testing.T) {
	f := fsys.NewMem()
	assert.NilError(t, f.WriteFile("/a/skip/x", nil, 0o644))
	assert.NilError(t, f.WriteFile("/a/keep", nil, 0o644))
	var seen []string
	assert.NilError(t, fsys.Walk(f, "/a", func(name string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() && name == "/a/skip" {
			return fs.SkipDir
		}
		seen = append(seen, name)
		return nil
	}))
	assert.DeepEqual(t, seen, []string{"/a", "/a/keep"})

	called := false
	err := fsys.Walk(f, "/missing", func(_ string, _ fs.FileInfo, err error) error {
		called = true
		return err
	})
	assert.Assert(t, called && errors.Is(err, fs.ErrNotExist), err)
}

func TestMemRefusesWhatAFilesystemRefuses(t *testing.T) {
	m := fsys.NewMem()
	assert.NilError(t, m.WriteFile("/f", []byte("x"), 0o644))
	assert.NilError(t, m.MkdirAll("/d/e", 0o755))
	assert.Assert(t, m.WriteFile("/d", nil, 0o644) != nil, "a directory is not a file")
	assert.Assert(t, m.Append("/d", nil) != nil)
	_, err := m.ReadFile("/d")
	assert.Assert(t, err != nil)
	_, err = m.ReadDir("/f")
	assert.Assert(t, err != nil, "a file is not a directory")
	assert.Assert(t, m.MkdirAll("/f/g", 0o755) != nil)
	assert.Assert(t, m.WriteFile("/f/g", nil, 0o644) != nil)
	assert.Assert(t, m.Remove("/d") != nil, "a directory holding something stays")
	assert.Assert(t, m.Remove("/") != nil)
	assert.Assert(t, m.Rename("/f", "/nowhere/f") != nil)
	assert.Assert(t, m.Rename("/f", "/d") != nil)
	assert.Assert(t, m.Rename("/missing", "/x") != nil)
	assert.Assert(t, m.Rename("/d", "/d/e/in") != nil)
	assert.Assert(t, m.Rename("/d", "/f") != nil)
	assert.NilError(t, m.MkdirAll("/full/x", 0o755))
	assert.Assert(t, m.Rename("/d", "/full") != nil)
	assert.NilError(t, m.Rename("/f", "/f"))
	exists, err := fsys.Exists(m, "/f")
	assert.NilError(t, err)
	assert.Assert(t, exists)
}

func TestCleaningACleanNameDoesNotAllocate(t *testing.T) {
	if n := testing.AllocsPerRun(100, func() { fsys.Clean("/a/b.yaml") }); n != 0 {
		t.Errorf("Clean allocated %v times", n)
	}
	for in, want := range map[string]string{"a/b": "/a/b", `a\b`: "/a/b", "/a/../b": "/b", "": "/"} {
		assert.Equal(t, fsys.Clean(in), want)
	}
}
