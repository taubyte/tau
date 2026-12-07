package fsys

import (
	"io/fs"
	"os"
	"path/filepath"
)

// Dir is the operating system's filesystem below root.
type Dir string

func (d Dir) real(name string) string {
	return filepath.Join(string(d), filepath.FromSlash(Clean(name)))
}

func (d Dir) Stat(name string) (fs.FileInfo, error) { return os.Stat(d.real(name)) }

func (d Dir) ReadFile(name string) ([]byte, error) { return os.ReadFile(d.real(name)) }

func (d Dir) ReadDir(name string) ([]fs.FileInfo, error) {
	entries, err := os.ReadDir(d.real(name))
	if err != nil {
		return nil, err
	}
	out := make([]fs.FileInfo, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, nil
}

func (d Dir) WriteFile(name string, data []byte, perm fs.FileMode) error {
	return d.write(name, data, os.O_TRUNC, perm)
}

func (d Dir) Append(name string, data []byte) error {
	return d.write(name, data, os.O_APPEND, 0o640)
}

// write puts data in name opened with flag, and syncs it before returning.
func (d Dir) write(name string, data []byte, flag int, perm fs.FileMode) error {
	real := d.real(name)
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(real, os.O_CREATE|os.O_WRONLY|flag, perm)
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

func (d Dir) Mkdir(name string, perm fs.FileMode) error    { return os.Mkdir(d.real(name), perm) }
func (d Dir) MkdirAll(name string, perm fs.FileMode) error { return os.MkdirAll(d.real(name), perm) }
func (d Dir) Remove(name string) error                     { return os.Remove(d.real(name)) }
func (d Dir) RemoveAll(name string) error                  { return os.RemoveAll(d.real(name)) }
func (d Dir) Rename(oldname, newname string) error {
	return os.Rename(d.real(oldname), d.real(newname))
}
