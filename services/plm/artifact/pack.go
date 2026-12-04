package artifact

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"github.com/taubyte/tau/pkg/invoke/warp/archive"
	"github.com/taubyte/tau/pkg/specs"
)

// The warp tier reads a zip whose manifest names the entry module
// (pkg/invoke/warp/archive). Output names the entry, and the archive is the
// entry's directory, whole: a Python package's modules, a bundle's chunks and
// source maps, and any compiled forms the author's build left beside them.

// product is what a build in dir left behind for spec, as the tier that runs it
// reads it.
func product(dir string, spec Spec) (io.ReadCloser, error) {
	if spec.Type == specs.PackageTypeWarp {
		return packWarp(dir, spec.Output)
	}
	return collect(dir, spec.Output)
}

// packWarp packs the directory of the entry at output into a warp archive.
func packWarp(dir, output string) (io.ReadCloser, error) {
	entryPath := joinWithin(dir, output)
	info, err := os.Lstat(entryPath)
	switch {
	case os.IsNotExist(err):
		return nil, fmt.Errorf("artifact: the build left nothing at %q", output)
	case err != nil:
		return nil, fmt.Errorf("artifact: reading %q: %w", output, err)
	case info.IsDir():
		return nil, fmt.Errorf("artifact: the build left a directory at %q, and a warp package's output is its entry module", output)
	}
	root := filepath.Dir(entryPath)
	entry := filepath.Base(entryPath)

	files := map[string][]byte{}
	budget := int64(archive.DefaultMax)
	err = filepath.WalkDir(root, func(file string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, file)
		if err != nil {
			return err
		}
		named := path.Join(path.Dir(filepath.ToSlash(output)), filepath.ToSlash(rel))
		body, err := readProduct(file, named, &budget)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = body
		return nil
	})
	if err != nil {
		return nil, err
	}

	var packed bytes.Buffer
	if err := archive.Write(&packed, entry, files); err != nil {
		return nil, fmt.Errorf("artifact: packing %q: %w", output, err)
	}
	return io.NopCloser(&packed), nil
}

// readProduct reads one built file within budget, refusing a link.
func readProduct(file, named string, budget *int64) ([]byte, error) {
	info, err := os.Lstat(file)
	if os.IsNotExist(err) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("artifact: reading %q: %w", named, err)
	}
	switch {
	case !info.Mode().IsRegular():
		return nil, fmt.Errorf("artifact: the build left %q as a link or a device, and only a file it wrote is packed", named)
	case info.Size() > *budget:
		return nil, fmt.Errorf("artifact: %q makes the archive larger than the %d bytes the warp tier reads", named, archive.DefaultMax)
	}

	body, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("artifact: reading %q: %w", named, err)
	}
	*budget -= int64(len(body))
	return body, nil
}
