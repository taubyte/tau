//go:build js && wasm

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"syscall/js"
	"time"

	"github.com/taubyte/tau/pkg/fsys"
)

// jsFs adapts synchronous JS filesystem primitives into an fsys.FS, so a session
// edited in the page can save back where it read from.
//
//	readFile(path)        -> Uint8Array | string | null   (null if missing)
//	writeFile(path, data) -> void                          (data is a Uint8Array)
//	readdir(path)         -> string[]                      (child base names)
//	stat(path)            -> { isDir: bool, size: number } | null
//	mkdir(path)           -> void                          (idempotent; may no-op)
//	remove(path)          -> void                          (a directory with all it holds)
type jsFs struct {
	p js.Value // the primitives object
}

var _ fsys.FS = (*jsFs)(nil)

// isSyncFs says whether a JS value is a filesystem rather than a {path: contents}
// map. Two consumers reach this wasm and they hand it different things — see the
// note on compileFn — and a callable `readFile` is what tells them apart.
func isSyncFs(v js.Value) bool {
	return v.Type() == js.TypeObject && v.Get("readFile").Type() == js.TypeFunction
}

// safeCall converts a thrown JS exception, which arrives here as a Go panic, into an
// error — so a page whose fs refuses a path fails the call rather than the module.
func (f *jsFs) safeCall(method string, args ...any) (res js.Value, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("js %s failed: %v", method, r)
		}
	}()
	return f.p.Call(method, args...), nil
}

func jsToBytes(v js.Value) []byte {
	if v.Type() == js.TypeString {
		return []byte(v.String())
	}
	buf := make([]byte, v.Get("length").Int())
	js.CopyBytesToGo(buf, v)
	return buf
}

func bytesToJS(b []byte) js.Value {
	u8 := js.Global().Get("Uint8Array").New(len(b))
	js.CopyBytesToJS(u8, b)
	return u8
}

func missing(res js.Value) bool { return res.IsNull() || res.IsUndefined() }

func (f *jsFs) Stat(name string) (fs.FileInfo, error) {
	name = fsys.Clean(name)
	res, err := f.safeCall("stat", name)
	if err != nil {
		return nil, err
	}
	if missing(res) {
		return nil, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	return &jsFileInfo{
		name: path.Base(name),
		size: int64(res.Get("size").Int()),
		dir:  res.Get("isDir").Bool(),
	}, nil
}

func (f *jsFs) ReadFile(name string) ([]byte, error) {
	name = fsys.Clean(name)
	res, err := f.safeCall("readFile", name)
	if err != nil {
		return nil, err
	}
	if missing(res) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return jsToBytes(res), nil
}

func (f *jsFs) ReadDir(name string) ([]fs.FileInfo, error) {
	name = fsys.Clean(name)
	res, err := f.safeCall("readdir", name)
	if err != nil {
		return nil, err
	}
	n := res.Length()
	out := make([]fs.FileInfo, 0, n)
	for i := 0; i < n; i++ {
		info, err := f.Stat(path.Join(name, res.Index(i).String()))
		if err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out, nil
}

func (f *jsFs) WriteFile(name string, data []byte, perm fs.FileMode) error {
	name = fsys.Clean(name)
	f.MkdirAll(path.Dir(name), perm)
	_, err := f.safeCall("writeFile", name, bytesToJS(data))
	return err
}

func (f *jsFs) Append(name string, data []byte) error {
	old, err := f.ReadFile(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return f.WriteFile(name, append(old, data...), 0o644)
}

// Directories are implicit on the JS side — derived from the file paths — so mkdir
// asks the page to keep one and never fails on its answer.
func (f *jsFs) Mkdir(name string, _ fs.FileMode) error {
	f.safeCall("mkdir", fsys.Clean(name))
	return nil
}

func (f *jsFs) MkdirAll(name string, perm fs.FileMode) error { return f.Mkdir(name, perm) }

func (f *jsFs) Remove(name string) error {
	_, err := f.safeCall("remove", fsys.Clean(name))
	return err
}

func (f *jsFs) RemoveAll(name string) error { return f.Remove(name) }

// Rename copies every file under oldname to newname, then removes oldname: the page
// offers no move of its own.
func (f *jsFs) Rename(oldname, newname string) error {
	from, to := fsys.Clean(oldname), fsys.Clean(newname)
	err := fsys.Walk(f, from, func(name string, info fs.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		data, err := f.ReadFile(name)
		if err != nil {
			return err
		}
		return f.WriteFile(to+strings.TrimPrefix(name, from), data, info.Mode())
	})
	if err != nil {
		return err
	}
	return f.Remove(from)
}

// jsFileInfo is static: the browser filesystem tracks no times.
type jsFileInfo struct {
	name string
	size int64
	dir  bool
}

func (i *jsFileInfo) Name() string { return i.name }
func (i *jsFileInfo) Size() int64  { return i.size }
func (i *jsFileInfo) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}
func (i *jsFileInfo) ModTime() time.Time { return time.Time{} }
func (i *jsFileInfo) IsDir() bool        { return i.dir }
func (i *jsFileInfo) Sys() any           { return nil }
