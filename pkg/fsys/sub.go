package fsys

import (
	"io/fs"
	"path"
	"strings"
)

// Sub is base seen from dir down. A name climbing above dir is refused rather than
// read as one inside it, so a path that came from outside cannot name what it did
// not mean.
func Sub(base FS, dir string) FS { return sub{base: base, dir: Clean(dir)} }

type sub struct {
	base FS
	dir  string
}

func (s sub) at(op, name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	rel := path.Clean(strings.TrimLeft(name, "/"))
	switch {
	case rel == ".." || strings.HasPrefix(rel, "../"):
		return "", pathError(op, name, fs.ErrPermission)
	case rel == ".":
		return s.dir, nil
	case s.dir != "/":
		return s.dir + "/" + rel, nil
	case len(name) == len(rel)+1 && name[1:] == rel:
		return name, nil
	default:
		return "/" + rel, nil
	}
}

func (s sub) Stat(name string) (fs.FileInfo, error) {
	n, err := s.at("stat", name)
	if err != nil {
		return nil, err
	}
	return s.base.Stat(n)
}

func (s sub) ReadFile(name string) ([]byte, error) {
	n, err := s.at("open", name)
	if err != nil {
		return nil, err
	}
	return s.base.ReadFile(n)
}

func (s sub) ReadDir(name string) ([]fs.FileInfo, error) {
	n, err := s.at("readdir", name)
	if err != nil {
		return nil, err
	}
	return s.base.ReadDir(n)
}

func (s sub) WriteFile(name string, data []byte, perm fs.FileMode) error {
	n, err := s.at("write", name)
	if err != nil {
		return err
	}
	return s.base.WriteFile(n, data, perm)
}

func (s sub) Append(name string, data []byte) error {
	n, err := s.at("write", name)
	if err != nil {
		return err
	}
	return s.base.Append(n, data)
}

func (s sub) Mkdir(name string, perm fs.FileMode) error {
	n, err := s.at("mkdir", name)
	if err != nil {
		return err
	}
	return s.base.Mkdir(n, perm)
}

func (s sub) MkdirAll(name string, perm fs.FileMode) error {
	n, err := s.at("mkdir", name)
	if err != nil {
		return err
	}
	return s.base.MkdirAll(n, perm)
}

func (s sub) Remove(name string) error {
	n, err := s.at("remove", name)
	if err != nil {
		return err
	}
	return s.base.Remove(n)
}

func (s sub) RemoveAll(name string) error {
	n, err := s.at("remove", name)
	if err != nil {
		return err
	}
	return s.base.RemoveAll(n)
}

func (s sub) Rename(oldname, newname string) error {
	from, err := s.at("rename", oldname)
	if err != nil {
		return err
	}
	to, err := s.at("rename", newname)
	if err != nil {
		return err
	}
	return s.base.Rename(from, to)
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
