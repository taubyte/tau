// Package aferofs hands an afero filesystem to what takes an fsys.FS. It is its own
// package because afero imports net/http, which a browser build must not link.
package aferofs

import (
	"io/fs"
	"os"
	"path"

	"github.com/spf13/afero"
	"github.com/taubyte/tau/pkg/fsys"
)

// New is a as an fsys.FS.
func New(a afero.Fs) fsys.FS { return adapter{a: a} }

type adapter struct{ a afero.Fs }

func (d adapter) Stat(name string) (fs.FileInfo, error) { return d.a.Stat(fsys.Clean(name)) }
func (d adapter) ReadFile(name string) ([]byte, error)  { return afero.ReadFile(d.a, fsys.Clean(name)) }
func (d adapter) ReadDir(name string) ([]fs.FileInfo, error) {
	return afero.ReadDir(d.a, fsys.Clean(name))
}

func (d adapter) WriteFile(name string, data []byte, perm fs.FileMode) error {
	n := fsys.Clean(name)
	if err := d.a.MkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	return afero.WriteFile(d.a, n, data, perm)
}

func (d adapter) Append(name string, data []byte) error {
	n := fsys.Clean(name)
	if err := d.a.MkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	f, err := d.a.OpenFile(n, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Mkdir needs the parent, which afero's in-memory filesystem would make silently.
func (d adapter) Mkdir(name string, perm fs.FileMode) error {
	n := fsys.Clean(name)
	if _, err := d.a.Stat(path.Dir(n)); err != nil {
		return &fs.PathError{Op: "mkdir", Path: n, Err: fs.ErrNotExist}
	}
	return d.a.Mkdir(n, perm)
}

func (d adapter) MkdirAll(name string, perm fs.FileMode) error {
	return d.a.MkdirAll(fsys.Clean(name), perm)
}
func (d adapter) Remove(name string) error    { return d.a.Remove(fsys.Clean(name)) }
func (d adapter) RemoveAll(name string) error { return d.a.RemoveAll(fsys.Clean(name)) }
func (d adapter) Rename(oldname, newname string) error {
	return d.a.Rename(fsys.Clean(oldname), fsys.Clean(newname))
}
