package fsys

import (
	"io/fs"
	"path"
)

// Sub is base seen from dir down: "/" is base's dir, and nothing above it is reachable.
func Sub(base FS, dir string) FS {
	if d := Clean(dir); d != "/" {
		return sub{base: base, dir: d}
	}
	return base
}

type sub struct {
	base FS
	dir  string
}

func (s sub) at(name string) string { return path.Join(s.dir, Clean(name)) }

func (s sub) Stat(name string) (fs.FileInfo, error)      { return s.base.Stat(s.at(name)) }
func (s sub) ReadFile(name string) ([]byte, error)       { return s.base.ReadFile(s.at(name)) }
func (s sub) ReadDir(name string) ([]fs.FileInfo, error) { return s.base.ReadDir(s.at(name)) }
func (s sub) WriteFile(name string, data []byte, perm fs.FileMode) error {
	return s.base.WriteFile(s.at(name), data, perm)
}
func (s sub) Append(name string, data []byte) error        { return s.base.Append(s.at(name), data) }
func (s sub) Mkdir(name string, perm fs.FileMode) error    { return s.base.Mkdir(s.at(name), perm) }
func (s sub) MkdirAll(name string, perm fs.FileMode) error { return s.base.MkdirAll(s.at(name), perm) }
func (s sub) Remove(name string) error                     { return s.base.Remove(s.at(name)) }
func (s sub) RemoveAll(name string) error                  { return s.base.RemoveAll(s.at(name)) }
func (s sub) Rename(oldname, newname string) error {
	return s.base.Rename(s.at(oldname), s.at(newname))
}

// ReadOnly is base with every write refused.
func ReadOnly(base FS) FS { return readOnly{base: base} }

type readOnly struct{ base FS }

func (r readOnly) Stat(name string) (fs.FileInfo, error)      { return r.base.Stat(name) }
func (r readOnly) ReadFile(name string) ([]byte, error)       { return r.base.ReadFile(name) }
func (r readOnly) ReadDir(name string) ([]fs.FileInfo, error) { return r.base.ReadDir(name) }
func (readOnly) WriteFile(name string, _ []byte, _ fs.FileMode) error {
	return pathError("write", name, fs.ErrPermission)
}
func (readOnly) Append(name string, _ []byte) error {
	return pathError("write", name, fs.ErrPermission)
}
func (readOnly) Mkdir(name string, _ fs.FileMode) error {
	return pathError("mkdir", name, fs.ErrPermission)
}
func (readOnly) MkdirAll(name string, _ fs.FileMode) error {
	return pathError("mkdir", name, fs.ErrPermission)
}
func (readOnly) Remove(name string) error    { return pathError("remove", name, fs.ErrPermission) }
func (readOnly) RemoveAll(name string) error { return pathError("remove", name, fs.ErrPermission) }
func (readOnly) Rename(oldname, _ string) error {
	return pathError("rename", oldname, fs.ErrPermission)
}
