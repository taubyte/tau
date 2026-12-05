package warp

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	engine "github.com/samyfodil/warp/js"

	"github.com/taubyte/tau/pkg/invoke/warp/archive"
)

// bundle.go reads the archive an artifact is and serves its modules to an engine.
// A JS module loads compiled when its unit ships beside it and this engine wrote
// it, and from source otherwise. Python sees the archive as a read-only
// directory and imports from it as CPython imports from a folder.

// DefaultMaxArchive bounds an archive, packed and unpacked, unless WithMaxArchive
// says otherwise.
const DefaultMaxArchive = archive.DefaultMax

var (
	// ErrBadArchive is an artifact that is not an archive this tier can read.
	ErrBadArchive = errors.New("warp: the artifact is not a function archive")

	// ErrArchiveFormat is an archive written in a layout this tier does not
	// know, which a newer node may.
	ErrArchiveFormat = errors.New("warp: the archive is in a format this tier does not read")

	// ErrNoEntry is an archive whose manifest names an entry it does not hold.
	ErrNoEntry = errors.New("warp: the archive does not hold its entry module")

	// ErrNoModule is an import of something the archive does not hold.
	ErrNoModule = errors.New("js: no such module in the archive")

	// ErrCompiled is a compiled form that is not one this engine can run for
	// a reason other than another engine having written it.
	ErrCompiled = errors.New("warp: a compiled form in the archive does not load")
)

// bundle is an archive, read and checked.
type bundle struct {
	entry string
	lang  string

	// files is every member but the manifest; dir is the archive itself, as
	// the directory a Python program sees.
	files map[string][]byte
	dir   fs.FS

	// broken is the first compiled form that did not load. The engine hands
	// the module a TypeError in its place, so a start that fails reports this.
	broken error
}

func readBundle(data []byte, max int64) (*bundle, error) {
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadArchive, err)
	}

	members := map[string][]byte{}
	budget := max
	for _, f := range z.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if f.Name != archive.ManifestName {
			if err := archive.CheckName(f.Name); err != nil {
				return nil, fmt.Errorf("%w: %v", ErrBadArchive, err)
			}
		}
		if _, dup := members[f.Name]; dup {
			return nil, fmt.Errorf("%w: it holds %q twice", ErrBadArchive, f.Name)
		}
		body, err := readMember(f, &budget)
		if err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrBadArchive, f.Name, err)
		}
		members[f.Name] = body
	}

	raw, ok := members[archive.ManifestName]
	if !ok {
		return nil, fmt.Errorf("%w: it has no %s", ErrBadArchive, archive.ManifestName)
	}
	var m archive.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("%w: its manifest: %v", ErrBadArchive, err)
	}
	if m.Format != archive.Format {
		return nil, fmt.Errorf("%w: format %d, and this tier reads %d", ErrArchiveFormat, m.Format, archive.Format)
	}

	delete(members, archive.ManifestName)
	for name := range members {
		if source, ok := archive.SourceOf(name); ok {
			if _, has := members[source]; !has {
				return nil, fmt.Errorf("%w: %v: %q has no %q", ErrBadArchive, archive.ErrOrphanCompile, name, source)
			}
		}
	}
	if !archive.Known(m.Language) {
		return nil, fmt.Errorf("%w: %v: %q", ErrBadArchive, archive.ErrNoLanguage, m.Language)
	}
	if _, ok := members[m.Entry]; !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoEntry, m.Entry)
	}
	b := &bundle{entry: m.Entry, lang: m.Language, files: members, dir: z}
	return b, nil
}

// readMember reads one member within what is left of the budget. A member is
// refused on the size it declares, and archive/zip refuses one that inflates
// past its declaration, so nothing is read beyond the budget.
func readMember(f *zip.File, budget *int64) ([]byte, error) {
	if f.UncompressedSize64 > uint64(*budget) {
		return nil, errors.New("the archive unpacks to more than this tier reads")
	}
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	body, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	*budget -= int64(len(body))
	return body, nil
}

func (b *bundle) host() engine.ModuleHost {
	return engine.ModuleHost{Resolve: b.resolve, Load: b.load, LoadProgram: b.loadProgram}
}

// resolve finds a module in the archive: relative to the importer, or from the
// root for "/". A bare specifier, `node:` included, is refused as a TypeError.
func (b *bundle) resolve(req engine.ModuleRequest) (string, error) {
	if len(req.Attributes) > 0 {
		return "", fmt.Errorf("%w: %q is imported with attributes, which this tier does not serve", ErrNoModule, req.Specifier)
	}
	var name string
	switch spec := req.Specifier; {
	case req.Referrer == "":
		name = spec
	case strings.HasPrefix(spec, "./"), strings.HasPrefix(spec, "../"):
		name = path.Join(path.Dir(req.Referrer), spec)
	case strings.HasPrefix(spec, "/"):
		name = strings.TrimPrefix(path.Clean(spec), "/")
	default:
		return "", fmt.Errorf("%w: %q is a package or a built-in, and this tier serves only what the archive holds", ErrNoModule, spec)
	}
	if _, ok := b.files[name]; !ok || !jsModule(name) {
		return "", fmt.Errorf("%w: %q, imported from %q", ErrNoModule, req.Specifier, req.Referrer)
	}
	return name, nil
}

// jsModule is whether name is a file JavaScript imports as a module.
func jsModule(name string) bool {
	ext := path.Ext(name)
	return ext == ".js" || ext == ".mjs"
}

func (b *bundle) load(key string) (string, error) { return string(b.files[key]), nil }

// loadProgram is key's compiled form, or nil to load its source: when none
// ships, or another engine wrote it.
func (b *bundle) loadProgram(key string) (*engine.Program, error) {
	unit, ok := b.files[archive.Compiled(b.lang, key)]
	if !ok {
		return nil, nil
	}
	p, err := engine.LoadProgram(unit)
	switch {
	case errors.Is(err, engine.ErrBytecodeVersion):
		return nil, nil
	case err != nil:
		err = fmt.Errorf("%w: %s: %w", ErrCompiled, archive.Compiled(b.lang, key), err)
	case !p.IsModule():
		err = fmt.Errorf("%w: %s was compiled as a script, and %s is imported as a module", ErrCompiled, archive.Compiled(b.lang, key), key)
	default:
		return p, nil
	}
	if b.broken == nil {
		b.broken = err
	}
	return nil, err
}
