package fsys

import (
	"errors"
	"io/fs"
	"path"
	"sort"
	"strings"
	"sync"
)

// CoW layers writes in memory over a base it never writes. A delete is a whiteout,
// so a file only the base holds disappears too, and the layer plus the whiteouts are
// exactly the changeset over the base.
type CoW struct {
	base  FS
	layer *Mem

	mu      sync.Mutex
	deleted map[string]bool
}

// NewCoW is a fresh layer over base.
func NewCoW(base FS) *CoW {
	return &CoW{base: base, layer: NewMem(), deleted: map[string]bool{}}
}

// Changed is the changeset over the base: the files written and the paths deleted.
func (c *CoW) Changed() (written []string, deleted []string) {
	Walk(c.layer, "/", func(name string, info fs.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			written = append(written, name)
		}
		return nil
	})
	c.mu.Lock()
	for d := range c.deleted {
		deleted = append(deleted, d)
	}
	c.mu.Unlock()
	sort.Strings(deleted)
	return written, deleted
}

func covers(d, n string) bool { return n == d || strings.HasPrefix(n, strings.TrimSuffix(d, "/")+"/") }

func (c *CoW) hidden(n string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for d := range c.deleted {
		if covers(d, n) {
			return true
		}
	}
	return false
}

// unhide clears the whiteouts covering n, which a write re-creates.
func (c *CoW) unhide(n string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for d := range c.deleted {
		if covers(d, n) {
			delete(c.deleted, d)
		}
	}
}

func (c *CoW) Stat(name string) (fs.FileInfo, error) {
	n := Clean(name)
	if c.hidden(n) {
		return nil, pathError("stat", n, fs.ErrNotExist)
	}
	if info, err := c.layer.Stat(n); err == nil {
		return info, nil
	}
	return c.base.Stat(n)
}

func (c *CoW) ReadFile(name string) ([]byte, error) {
	n := Clean(name)
	if c.hidden(n) {
		return nil, pathError("open", n, fs.ErrNotExist)
	}
	if data, err := c.layer.ReadFile(n); err == nil {
		return data, nil
	}
	return c.base.ReadFile(n)
}

func (c *CoW) ReadDir(name string) ([]fs.FileInfo, error) {
	n := Clean(name)
	if c.hidden(n) {
		return nil, pathError("open", n, fs.ErrNotExist)
	}
	upper, upperErr := c.layer.ReadDir(n)
	lower, lowerErr := c.base.ReadDir(n)
	if upperErr != nil && lowerErr != nil {
		return nil, lowerErr
	}
	seen := map[string]bool{}
	var out []fs.FileInfo
	for _, set := range [][]fs.FileInfo{upper, lower} {
		for _, e := range set {
			if seen[e.Name()] || c.hidden(path.Join(n, e.Name())) {
				continue
			}
			seen[e.Name()] = true
			out = append(out, e)
		}
	}
	sortInfos(out)
	return out, nil
}

func (c *CoW) WriteFile(name string, data []byte, perm fs.FileMode) error {
	n := Clean(name)
	c.unhide(n)
	return c.layer.WriteFile(n, data, perm)
}

func (c *CoW) Append(name string, data []byte) error {
	n := Clean(name)
	c.unhide(n)
	if _, err := c.layer.Stat(n); errors.Is(err, fs.ErrNotExist) {
		below, err := c.base.ReadFile(n)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		data = append(below, data...)
	}
	return c.layer.Append(n, data)
}

func (c *CoW) Mkdir(name string, perm fs.FileMode) error {
	n := Clean(name)
	if _, err := c.Stat(n); err == nil {
		return pathError("mkdir", n, fs.ErrExist)
	}
	if isDir, err := IsDir(c, path.Dir(n)); err != nil || !isDir {
		return pathError("mkdir", n, fs.ErrNotExist)
	}
	c.unhide(n)
	return c.layer.MkdirAll(n, perm)
}

func (c *CoW) MkdirAll(name string, perm fs.FileMode) error {
	n := Clean(name)
	c.unhide(n)
	return c.layer.MkdirAll(n, perm)
}

func (c *CoW) Remove(name string) error {
	n := Clean(name)
	if _, err := c.Stat(n); err != nil {
		return pathError("remove", n, fs.ErrNotExist)
	}
	c.layer.RemoveAll(n)
	c.whiteout(n)
	return nil
}

func (c *CoW) RemoveAll(name string) error {
	n := Clean(name)
	if c.hidden(n) {
		return nil
	}
	c.layer.RemoveAll(n)
	c.whiteout(n)
	return nil
}

func (c *CoW) whiteout(n string) {
	c.mu.Lock()
	c.deleted[n] = true
	c.mu.Unlock()
}

// Rename copies oldname's tree to newname and removes oldname, since what is in the
// base cannot be moved.
func (c *CoW) Rename(oldname, newname string) error {
	o, n := Clean(oldname), Clean(newname)
	if o == n {
		return nil
	}
	if covers(o, n) {
		return pathError("rename", n, fs.ErrInvalid)
	}
	err := Walk(c, o, func(name string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		to := path.Join(n, strings.TrimPrefix(name, o))
		if info.IsDir() {
			return c.MkdirAll(to, info.Mode().Perm())
		}
		data, err := c.ReadFile(name)
		if err != nil {
			return err
		}
		return c.WriteFile(to, data, info.Mode().Perm())
	})
	if err != nil {
		return err
	}
	return c.RemoveAll(o)
}
