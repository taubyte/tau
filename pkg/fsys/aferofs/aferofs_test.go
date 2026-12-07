package aferofs_test

import (
	"errors"
	"os"
	"testing"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/fsys/aferofs"
	"github.com/taubyte/tau/pkg/fsys/fsystest"
	"gotest.tools/v3/assert"
)

func TestAfero(t *testing.T) {
	fsystest.Run(t, func(*testing.T) fsys.FS { return aferofs.New(afero.NewMemMapFs()) })
}

func TestAferoOnDisk(t *testing.T) {
	fsystest.Run(t, func(t *testing.T) fsys.FS { return aferofs.New(afero.NewBasePathFs(afero.NewOsFs(), t.TempDir())) })
}

// failing refuses to open files, or hands out files whose Write or Sync fails.
type failing struct {
	afero.Fs
	open, write, sync bool
}

func (f failing) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	if f.open {
		return nil, errDisk
	}
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return failingFile{File: file, write: f.write, sync: f.sync}, nil
}

type failingFile struct {
	afero.File
	write, sync bool
}

var errDisk = errors.New("disk gone")

func (f failingFile) Write(p []byte) (int, error) {
	if f.write {
		return 0, errDisk
	}
	return f.File.Write(p)
}

func (f failingFile) Sync() error {
	if f.sync {
		return errDisk
	}
	return f.File.Sync()
}

func TestAWriteThatFailsIsReported(t *testing.T) {
	assert.Assert(t, aferofs.New(afero.NewReadOnlyFs(afero.NewMemMapFs())).WriteFile("/a/b", nil, 0o644) != nil)

	for _, f := range []failing{{open: true}, {write: true}, {sync: true}} {
		f.Fs = afero.NewMemMapFs()
		assert.ErrorIs(t, aferofs.New(f).WriteFile("/x", []byte("x"), 0o644), errDisk)
		assert.ErrorIs(t, aferofs.New(f).Append("/x", []byte("x")), errDisk)
	}
}
