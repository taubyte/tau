// Package fsys is the filesystem tcc and yaseer read and write through: the calls
// they make and nothing else, so a browser build links no OS or network code.
// Paths are slash-separated and rooted at "/".
package fsys

import (
	"errors"
	"io/fs"
	"path"
	"sort"
	"strings"
)

// FS is a filesystem a project lives in.
type FS interface {
	Stat(name string) (fs.FileInfo, error)
	ReadFile(name string) ([]byte, error)
	// ReadDir lists a directory's entries sorted by name.
	ReadDir(name string) ([]fs.FileInfo, error)
	// WriteFile creates or truncates name, making its parent directories, and
	// returns once it is durable where the filesystem can make it so.
	WriteFile(name string, data []byte, perm fs.FileMode) error
	// Append adds data at the end of name, creating it, and returns once it is
	// durable where the filesystem can make it so.
	Append(name string, data []byte) error
	Mkdir(name string, perm fs.FileMode) error
	MkdirAll(name string, perm fs.FileMode) error
	Remove(name string) error
	RemoveAll(name string) error
	Rename(oldname, newname string) error
}

// Clean is name as every implementation keys it: rooted, slash-separated, cleaned.
func Clean(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if !strings.HasPrefix(name, "/") {
		name = "/" + name
	}
	return path.Clean(name)
}

// WalkFunc is called for every file and directory Walk visits.
type WalkFunc func(name string, info fs.FileInfo, err error) error

// Walk visits root and everything under it, directories before their entries, in
// name order. fn returning fs.SkipDir on a directory skips its entries.
func Walk(fsys FS, root string, fn WalkFunc) error {
	info, err := fsys.Stat(root)
	if err != nil {
		return fn(root, nil, err)
	}
	err = walk(fsys, root, info, fn)
	if errors.Is(err, fs.SkipDir) {
		return nil
	}
	return err
}

func walk(fsys FS, name string, info fs.FileInfo, fn WalkFunc) error {
	if err := fn(name, info, nil); err != nil || !info.IsDir() {
		return err
	}
	entries, err := fsys.ReadDir(name)
	if err != nil {
		return fn(name, info, err)
	}
	for _, e := range entries {
		err := walk(fsys, path.Join(name, e.Name()), e, fn)
		if errors.Is(err, fs.SkipDir) && e.IsDir() {
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Exists reports whether name is there. A failure other than its absence is returned.
func Exists(fsys FS, name string) (bool, error) {
	_, err := fsys.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// IsDir reports whether name is a directory.
func IsDir(fsys FS, name string) (bool, error) {
	info, err := fsys.Stat(name)
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

func sortInfos(infos []fs.FileInfo) {
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
}

func pathError(op, name string, err error) error {
	return &fs.PathError{Op: op, Path: name, Err: err}
}
