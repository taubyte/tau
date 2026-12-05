// Package archive is the artifact a warp package ships as: a zip of its modules,
// their resources and any compiled forms, with a manifest naming the language the
// package declares, its entry module and the engine that packed it. A compiled
// form is warp's unit for one module, named as warp names it ("<module>.wjs",
// "<module>.wpy"), and always ships beside its source, since a unit loads only on
// the engine that wrote it. The cache key is the warp module version plus
// engine.BytecodeVersion; a "(devel)" build identifies no code.
package archive

import (
	"archive/zip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"runtime/debug"
	"sort"
	"strings"

	warparchive "github.com/samyfodil/warp/archive"
	engine "github.com/samyfodil/warp/js"

	"github.com/taubyte/tau/pkg/specs"
)

const (
	// ManifestName is the member that says what the rest of the archive is.
	ManifestName = "manifest.json"

	// Format is the version of this layout. A reader refuses one it does not
	// know rather than guessing at it.
	Format = 2

	// DefaultMax bounds an archive, packed and unpacked: what the tier reads
	// unless told otherwise, and so what a build packs at most.
	DefaultMax = 64 << 20

	// modulePath is the engine's module path in a binary's build info.
	modulePath = "github.com/samyfodil/warp"
)

var (
	ErrBadName       = errors.New("archive: a member name must be a clean relative path")
	ErrNoEntry       = errors.New("archive: the entry is not one of the files")
	ErrCompiledEntry = errors.New("archive: the entry must be a source module, not a compiled form")
	ErrOrphanCompile = errors.New("archive: a compiled form must ship beside its source")
	ErrNoLanguage    = errors.New("archive: a warp package is in javascript or python")
)

// The languages a package runs in, as it declares them.
const (
	JavaScript = specs.PackageWarpLanguageJavascript
	Python     = specs.PackageWarpLanguagePython
)

// unitExt is the extension of a compiled form in each language, as warp names it.
var unitExt = map[string]string{
	JavaScript: warparchive.UnitExt["js"],
	Python:     warparchive.UnitExt["py"],
}

// Known says whether warp runs language.
func Known(language string) bool {
	_, ok := unitExt[language]
	return ok
}

// Compiled is the name of the compiled form of the module name, in language.
func Compiled(language, name string) string { return name + unitExt[language] }

// SourceOf is the module a compiled form was compiled from, if name is one.
func SourceOf(name string) (string, bool) {
	for _, ext := range unitExt {
		if source, ok := strings.CutSuffix(name, ext); ok && source != "" {
			return source, true
		}
	}
	return "", false
}

// Manifest is what manifest.json holds.
type Manifest struct {
	Format   int    `json:"format"`
	Language string `json:"language"`
	Entry    string `json:"entry"`
	Engine   Engine `json:"engine"`
}

// Engine is what compiled an archive's compiled forms. JS and Python share
// one bytecode, so one version names both.
type Engine struct {
	Warp     string `json:"warp"`
	Bytecode string `json:"bytecode"`
}

// Current is the engine this binary runs.
func Current() Engine {
	return Engine{Warp: warpVersion(), Bytecode: engine.BytecodeVersion()}
}

func warpVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return versionIn(info.Deps)
	}
	return ""
}

func versionIn(deps []*debug.Module) string {
	for _, dep := range deps {
		if dep.Path != modulePath {
			continue
		}
		if dep.Replace != nil {
			return dep.Replace.Version
		}
		return dep.Version
	}
	return ""
}

// CheckName refuses a member name that is not a clean, relative, slash-separated
// path, or is the manifest's, so a module cannot have two names.
func CheckName(name string) error {
	if name == "" || name == ManifestName || strings.HasPrefix(name, "/") ||
		strings.Contains(name, `\`) || path.Clean(name) != name ||
		name == ".." || strings.HasPrefix(name, "../") {
		return fmt.Errorf("%w: %q", ErrBadName, name)
	}
	return nil
}

// Write packs files as an archive in language whose entry module is entry,
// stamped with this binary's engine. Whether a module ships compiled is the
// author's build's choice; a compiled form another engine wrote is not refused,
// since the tier runs its source instead.
//
// The output is deterministic: members are sorted and carry no timestamps, so
// one build produces one digest.
func Write(w io.Writer, language, entry string, files map[string][]byte) error {
	if !Known(language) {
		return fmt.Errorf("%w: %q", ErrNoLanguage, language)
	}
	if _, ok := files[entry]; !ok {
		return fmt.Errorf("%w: %q", ErrNoEntry, entry)
	}
	names := make([]string, 0, len(files))
	for name := range files {
		if err := CheckName(name); err != nil {
			return err
		}
		if source, ok := SourceOf(name); ok {
			if _, has := files[source]; !has {
				return fmt.Errorf("%w: %q has no %q", ErrOrphanCompile, name, source)
			}
		}
		names = append(names, name)
	}
	if _, compiled := SourceOf(entry); compiled {
		return fmt.Errorf("%w: %q", ErrCompiledEntry, entry)
	}
	sort.Strings(names)

	manifest, err := json.Marshal(Manifest{Format: Format, Language: language, Entry: entry, Engine: Current()})
	if err != nil {
		return err
	}

	z := zip.NewWriter(w)
	if err := member(z, ManifestName, manifest); err != nil {
		return err
	}
	for _, name := range names {
		if err := member(z, name, files[name]); err != nil {
			return err
		}
	}
	return z.Close()
}

// member deflates every file: a compiled unit is about seven times its source
// and compresses well.
func member(z *zip.Writer, name string, data []byte) error {
	f, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate})
	if err == nil {
		_, err = f.Write(data)
	}
	return err
}
