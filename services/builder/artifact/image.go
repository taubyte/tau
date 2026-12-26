package artifact

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"

	"github.com/taubyte/tau/pkg/containers"
)

// image.go builds a package's Dockerfile into an image. Its source is the build's
// context, and the image is the product: the archive it saves as, naming no
// reference, which the registry keeps as the tree of its files.

// image builds spec's Dockerfile and answers the image as the archive it saves as.
// The image is on this machine only until the archive is closed, which removes it.
func (c *Containers) image(ctx context.Context, spec Spec, log io.Writer) (io.ReadCloser, error) {
	buildContext, err := dockerContext(joinWithin(spec.Dir, spec.Path), spec.Dockerfile)
	if err != nil {
		return nil, err
	}
	defer buildContext.Close()

	name, err := builtName()
	if err != nil {
		return nil, err
	}
	options := []containers.ImageOption{
		containers.Build(buildContext),
		containers.Rebuild(),
		containers.BuildFile(filepath.ToSlash(spec.Dockerfile)),
		containers.Target(spec.Target),
		containers.BuildArgs(spec.Variables),
		containers.Output(log),
	}
	if !c.open {
		options = append(options, containers.RestrictedBuildEgress())
	}
	image, err := c.client.Image(ctx, name, options...)
	if err != nil {
		return nil, err
	}
	archive, err := image.Save(ctx)
	if err != nil {
		return nil, errors.Join(err, image.Remove(context.WithoutCancel(ctx)))
	}
	return &built{ReadCloser: archive, image: image, ctx: context.WithoutCancel(ctx)}, nil
}

// builtName is a name no other build on this machine gives its image.
func builtName() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("artifact: naming a built image: %w", err)
	}
	return "tau-build-" + hex.EncodeToString(b[:]) + ":latest", nil
}

// built is a built image as the archive it saves as; closing it removes the image.
type built struct {
	io.ReadCloser
	image *containers.DockerImage
	ctx   context.Context
}

func (b *built) Close() error {
	return errors.Join(b.ReadCloser.Close(), b.image.Remove(b.ctx))
}

// dockerContext streams dir as the tar a Dockerfile build is given, leaving out what
// its .dockerignore names, as docker's own client does: the daemon applies none. The
// Dockerfile and the .dockerignore go whatever it says, as docker sends them. A link
// goes as a link, never followed, and anything but a file, a directory or a link is
// left out.
func dockerContext(dir, dockerfile string) (io.ReadCloser, error) {
	ignored, err := ignoredIn(dir, dockerfile)
	if err != nil {
		return nil, err
	}

	reader, writer := io.Pipe()
	go func() {
		archive := tar.NewWriter(writer)
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name, err := filepath.Rel(dir, path)
			if err != nil || name == "." {
				return err
			}
			name = filepath.ToSlash(name)
			if ignored != nil {
				skip, err := ignored.MatchesOrParentMatches(name)
				if err != nil {
					return err
				}
				if skip && entry.IsDir() && !ignored.Exclusions() {
					return filepath.SkipDir
				}
				if skip {
					return nil
				}
			}
			return contextEntry(archive, path, name, entry)
		})
		if err == nil {
			err = archive.Close()
		}
		writer.CloseWithError(err)
	}()
	return reader, nil
}

// ignoredIn is what dir's .dockerignore leaves out of its context, nil for none.
func ignoredIn(dir, dockerfile string) (*patternmatcher.PatternMatcher, error) {
	file, err := os.Open(filepath.Join(dir, ".dockerignore"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("artifact: reading the source's .dockerignore: %w", err)
	}
	defer file.Close()
	patterns, err := ignorefile.ReadAll(file)
	if err != nil {
		return nil, fmt.Errorf("artifact: reading the source's .dockerignore: %w", err)
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	patterns = append(patterns, "!.dockerignore", "!"+filepath.ToSlash(dockerfile))
	ignored, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, fmt.Errorf("artifact: the source's .dockerignore: %w", err)
	}
	return ignored, nil
}

// contextEntry writes one entry of a build's context.
func contextEntry(archive *tar.Writer, path, name string, entry fs.DirEntry) error {
	info, err := entry.Info()
	if err != nil {
		return err
	}
	var link string
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		if link, err = os.Readlink(path); err != nil {
			return err
		}
	case !info.Mode().IsRegular() && !info.IsDir():
		return nil
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	header.Name = name
	if info.IsDir() {
		header.Name += "/"
	}
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(archive, file)
	return err
}
