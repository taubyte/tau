// Package corpustest lays a project of instance/dream/projects out as the
// repositories it is pushed as, for a test that has a cloud build it. The corpus
// holds declarations only; the source a package builds from is a fixture: a crate
// of pkg/invoke/wasm/fixtures, a directory of its languages/, a script of
// pkg/invoke/warp/fixtures, or a Dockerfile's context of
// pkg/invoke/container/fixtures. The world every crate binds goes at wit/.
package corpustest

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
)

// Root is the root of the repository this package is in.
func Root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

// Dir is where the corpus declares the project name.
func Dir(name string) string {
	return filepath.Join(Root(), "instance", "dream", "projects", filepath.FromSlash(name))
}

// crateOf is the fixture crate a source path is: by its own name, unless named here.
var crateOf = map[string]string{"hello": "handler", "keeper": "cacher", "reader": "cacher"}

var (
	sourceLine = regexp.MustCompile(`(?m)^\s*source: (services/[a-z_]+)\s*$`)
	gitSource  = regexp.MustCompile(`git: (https://github\.com/acme/([a-z_-]+))\n(?:\s+branch: [a-z]+\n)?\s+path: (\S+)`)
)

// Assemble writes the project declared at from to dir as its configuration
// repository: the declarations, the source of each package built from a path of
// it, and the world.
func Assemble(from, dir string) error {
	if err := copyTree(from, dir); err != nil {
		return err
	}
	bodies, err := declarations(dir)
	if err != nil {
		return err
	}
	var sources []string
	for _, body := range bodies {
		for _, m := range sourceLine.FindAllStringSubmatch(body, -1) {
			if !slices.Contains(sources, m[1]) {
				sources = append(sources, m[1])
			}
		}
	}
	for _, source := range sources {
		if err := writeSource(source, filepath.Join(dir, source)); err != nil {
			return err
		}
	}
	if len(sources) == 0 {
		return nil
	}
	return writeWorld(dir)
}

// Code is a repository a package of an assembled project builds from, as its
// source.git names it: the URL, the repository's name, and the path of it the
// package builds.
type Code struct {
	URL, Name, Path string
}

// CodeOf is each code repository the declarations under dir name.
func CodeOf(dir string) ([]Code, error) {
	bodies, err := declarations(dir)
	if err != nil {
		return nil, err
	}
	var out []Code
	for _, body := range bodies {
		for _, m := range gitSource.FindAllStringSubmatch(body, -1) {
			out = append(out, Code{URL: m[1], Name: m[2], Path: m[3]})
		}
	}
	return out, nil
}

// Assemble writes c's repository to dir: the crate at its path, and the world.
func (c Code) Assemble(dir string) error {
	if err := Crate(crateFor(filepath.Base(c.Path)), filepath.Join(dir, c.Path)); err != nil {
		return err
	}
	return writeWorld(dir)
}

// Crate writes the fixture crate named to dir, as a source a package builds.
func Crate(crate, dir string) error {
	from := filepath.Join(Root(), "pkg", "invoke", "wasm", "fixtures", crate)
	for _, file := range []string{"Cargo.toml", "Cargo.lock", "src/lib.rs"} {
		if err := copyFile(filepath.Join(from, file), filepath.Join(dir, file)); err != nil {
			return err
		}
	}
	return nil
}

// writeSource writes the fixture a source path names to dir. A source nothing
// builds has none: a service's source is a path its author never fills when it
// names no build.
func writeSource(source, dir string) error {
	base := filepath.Base(source)
	if script := filepath.Join(Root(), "pkg", "invoke", "warp", "fixtures", base); isDir(script) {
		return copyTree(script, dir)
	}
	if image := filepath.Join(Root(), "pkg", "invoke", "container", "fixtures", base); isDir(image) {
		return copyTree(image, dir)
	}
	fixtures := filepath.Join(Root(), "pkg", "invoke", "wasm", "fixtures")
	if lang := filepath.Join(fixtures, "languages", base); isDir(lang) {
		return copyTree(lang, dir)
	}
	crate := crateFor(base)
	if !isDir(filepath.Join(fixtures, crate)) {
		return nil
	}
	return Crate(crate, dir)
}

func crateFor(base string) string {
	if named, ok := crateOf[base]; ok {
		return named
	}
	return base
}

func writeWorld(dir string) error {
	return copyTree(filepath.Join(Root(), "pkg", "invoke", "wasm", "wit"), filepath.Join(dir, "wit"))
}

// declarations is the body of each yaml file under dir.
func declarations(dir string) ([]string, error) {
	var bodies []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(p) != ".yaml" {
			return err
		}
		body, err := os.ReadFile(p)
		bodies = append(bodies, string(body))
		return err
	})
	return bodies, err
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o755)
		}
		return copyFile(p, filepath.Join(to, rel))
	})
}

func copyFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o644)
}
