package fsys

import (
	"io/fs"
	"path"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Mem is a filesystem held in memory. The zero value is not ready; use NewMem.
type Mem struct {
	mu    sync.RWMutex
	files map[string]memFile
	dirs  map[string]fs.FileMode
}

type memFile struct {
	data []byte
	mode fs.FileMode
}

// NewMem is an empty in-memory filesystem holding only "/".
func NewMem() *Mem {
	return &Mem{files: map[string]memFile{}, dirs: map[string]fs.FileMode{"/": fs.ModeDir | 0o755}}
}

func (m *Mem) Stat(name string) (fs.FileInfo, error) {
	n := Clean(name)
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.stat("stat", n)
}

func (m *Mem) stat(op, n string) (fs.FileInfo, error) {
	if mode, ok := m.dirs[n]; ok {
		return info{name: path.Base(n), mode: mode}, nil
	}
	if f, ok := m.files[n]; ok {
		return info{name: path.Base(n), size: int64(len(f.data)), mode: f.mode}, nil
	}
	return nil, pathError(op, n, fs.ErrNotExist)
}

func (m *Mem) ReadFile(name string) ([]byte, error) {
	n := Clean(name)
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, ok := m.files[n]
	if !ok {
		if _, dir := m.dirs[n]; dir {
			return nil, pathError("read", n, syscall.EISDIR)
		}
		return nil, pathError("open", n, fs.ErrNotExist)
	}
	return append([]byte(nil), f.data...), nil
}

func (m *Mem) ReadDir(name string) ([]fs.FileInfo, error) {
	n := Clean(name)
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.dirs[n]; !ok {
		if _, file := m.files[n]; file {
			return nil, pathError("readdir", n, syscall.ENOTDIR)
		}
		return nil, pathError("open", n, fs.ErrNotExist)
	}
	var out []fs.FileInfo
	for d, mode := range m.dirs {
		if d != "/" && path.Dir(d) == n {
			out = append(out, info{name: path.Base(d), mode: mode})
		}
	}
	for f, file := range m.files {
		if path.Dir(f) == n {
			out = append(out, info{name: path.Base(f), size: int64(len(file.data)), mode: file.mode})
		}
	}
	sortInfos(out)
	return out, nil
}

func (m *Mem) WriteFile(name string, data []byte, perm fs.FileMode) error {
	n := Clean(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dir := m.dirs[n]; dir {
		return pathError("open", n, syscall.EISDIR)
	}
	if err := m.mkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	m.files[n] = memFile{data: append([]byte(nil), data...), mode: perm.Perm()}
	return nil
}

func (m *Mem) Append(name string, data []byte) error {
	n := Clean(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, dir := m.dirs[n]; dir {
		return pathError("open", n, syscall.EISDIR)
	}
	if err := m.mkdirAll(path.Dir(n), 0o755); err != nil {
		return err
	}
	f, ok := m.files[n]
	if !ok {
		f.mode = 0o640
	}
	f.data = append(f.data, data...)
	m.files[n] = f
	return nil
}

func (m *Mem) Mkdir(name string, perm fs.FileMode) error {
	n := Clean(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.stat("mkdir", n); err == nil {
		return pathError("mkdir", n, fs.ErrExist)
	}
	if _, ok := m.dirs[path.Dir(n)]; !ok {
		return pathError("mkdir", n, fs.ErrNotExist)
	}
	m.dirs[n] = fs.ModeDir | perm.Perm()
	return nil
}

func (m *Mem) MkdirAll(name string, perm fs.FileMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.mkdirAll(Clean(name), perm)
}

func (m *Mem) mkdirAll(n string, perm fs.FileMode) error {
	if _, ok := m.dirs[n]; ok {
		return nil
	}
	if _, file := m.files[n]; file {
		return pathError("mkdir", n, syscall.ENOTDIR)
	}
	if err := m.mkdirAll(path.Dir(n), perm); err != nil {
		return err
	}
	m.dirs[n] = fs.ModeDir | perm.Perm()
	return nil
}

func (m *Mem) Remove(name string) error {
	n := Clean(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[n]; ok {
		delete(m.files, n)
		return nil
	}
	if _, ok := m.dirs[n]; !ok || n == "/" {
		return pathError("remove", n, fs.ErrNotExist)
	}
	if m.holds(n) {
		return pathError("remove", n, syscall.ENOTEMPTY)
	}
	delete(m.dirs, n)
	return nil
}

func (m *Mem) holds(dir string) bool {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	for f := range m.files {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	for d := range m.dirs {
		if strings.HasPrefix(d, prefix) {
			return true
		}
	}
	return false
}

func (m *Mem) RemoveAll(name string) error {
	n := Clean(name)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.removeAll(n)
	return nil
}

func (m *Mem) removeAll(n string) {
	prefix := strings.TrimSuffix(n, "/") + "/"
	for f := range m.files {
		if f == n || strings.HasPrefix(f, prefix) {
			delete(m.files, f)
		}
	}
	for d := range m.dirs {
		if (d == n || strings.HasPrefix(d, prefix)) && d != "/" {
			delete(m.dirs, d)
		}
	}
}

func (m *Mem) Rename(oldname, newname string) error {
	o, n := Clean(oldname), Clean(newname)
	m.mu.Lock()
	defer m.mu.Unlock()
	if o == n {
		return nil
	}
	if _, ok := m.dirs[path.Dir(n)]; !ok {
		return pathError("rename", n, fs.ErrNotExist)
	}
	if f, ok := m.files[o]; ok {
		if _, dir := m.dirs[n]; dir {
			return pathError("rename", n, syscall.EISDIR)
		}
		delete(m.files, o)
		m.files[n] = f
		return nil
	}
	mode, ok := m.dirs[o]
	if !ok || o == "/" {
		return pathError("rename", o, fs.ErrNotExist)
	}
	if n == "/" || strings.HasPrefix(n, o+"/") || strings.HasPrefix(o, n+"/") {
		return pathError("rename", n, syscall.EINVAL)
	}
	if _, file := m.files[n]; file {
		return pathError("rename", n, syscall.ENOTDIR)
	}
	if m.holds(n) {
		return pathError("rename", n, syscall.ENOTEMPTY)
	}
	prefix := o + "/"
	for f, file := range m.files {
		if strings.HasPrefix(f, prefix) {
			delete(m.files, f)
			m.files[n+"/"+strings.TrimPrefix(f, prefix)] = file
		}
	}
	for d, dm := range m.dirs {
		if strings.HasPrefix(d, prefix) {
			delete(m.dirs, d)
			m.dirs[n+"/"+strings.TrimPrefix(d, prefix)] = dm
		}
	}
	delete(m.dirs, o)
	m.dirs[n] = mode
	return nil
}

// info is the FileInfo of a file this package holds.
type info struct {
	name string
	size int64
	mode fs.FileMode
}

func (i info) Name() string       { return i.name }
func (i info) Size() int64        { return i.size }
func (i info) Mode() fs.FileMode  { return i.mode }
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.mode.IsDir() }
func (i info) Sys() any           { return nil }
