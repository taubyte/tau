//go:build linux

package containerd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/containerd/containerd"
	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/images"
	"github.com/containerd/containerd/images/archive"
	"github.com/containerd/containerd/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// Save exports the image's own manifest, for this machine's platform, under no
// name: containerd writes an OCI layout with docker's manifest.json beside it.
func (i *containerdImage) Save(ctx context.Context) (io.ReadCloser, error) {
	if i.backend.client == nil {
		return nil, fmt.Errorf("containerd client not initialized")
	}
	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)
	image, err := i.backend.client.GetImage(ctx, i.name)
	if err != nil {
		return nil, fmt.Errorf("failed to get image %s: %w", i.name, err)
	}
	store := i.backend.client.ContentStore()
	manifest, err := ownManifest(ctx, store, image.Target())
	if err != nil {
		return nil, fmt.Errorf("failed to find image %s's manifest for this platform: %w", i.name, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	reader, writer := io.Pipe()
	go func() {
		writer.CloseWithError(archive.Export(ctx, store, writer, archive.WithManifest(manifest)))
	}()
	return saved{PipeReader: reader, cancel: cancel}, nil
}

// ownManifest is the manifest of target a pull for this machine fetches: the best
// match of an index's platforms, the one a pull keeps. The others an index names,
// 386 beside amd64, were never fetched, so an archive naming them could not be
// loaded.
func ownManifest(ctx context.Context, store content.Provider, target ocispec.Descriptor) (ocispec.Descriptor, error) {
	var found []ocispec.Descriptor
	var record images.HandlerFunc = func(ctx context.Context, desc ocispec.Descriptor) ([]ocispec.Descriptor, error) {
		if images.IsManifestType(desc.MediaType) {
			found = append(found, desc)
			return nil, nil
		}
		return images.Children(ctx, store, desc)
	}
	matcher := platforms.Default()
	if err := images.Walk(ctx, images.LimitManifests(images.FilterPlatforms(record, matcher), matcher, 1), target); err != nil {
		return ocispec.Descriptor{}, err
	}
	if len(found) == 0 {
		return ocispec.Descriptor{}, fmt.Errorf("no manifest for %s: %w", platforms.Format(platforms.DefaultSpec()), errdefs.ErrNotFound)
	}
	return found[0], nil
}

// saved is an export as it streams; closing it ends the export.
type saved struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (s saved) Close() error {
	s.cancel()
	return s.PipeReader.Close()
}

// Load imports the archive, names its index this image's, and unpacks it: an
// imported image has content but no snapshot to create a container from. A load
// of the same image racing this one names it first, which is as good.
func (i *containerdImage) Load(ctx context.Context, archive io.Reader) error {
	if i.backend.client == nil {
		return fmt.Errorf("containerd client not initialized")
	}
	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)
	if _, err := i.backend.client.Import(ctx, archive, containerd.WithIndexName(i.name)); err != nil && !errdefs.IsAlreadyExists(err) {
		return fmt.Errorf("failed to import image %s: %w", i.name, err)
	}
	image, err := i.backend.client.GetImage(ctx, i.name)
	if err != nil {
		return fmt.Errorf("failed to read back loaded image %s: %w", i.name, err)
	}
	if err := image.Unpack(ctx, ""); err != nil {
		return fmt.Errorf("failed to unpack loaded image %s: %w", i.name, err)
	}
	return nil
}

// containerdImage implements the core.Image interface for containerd
type containerdImage struct {
	backend *Backend
	name    string
}

// Pull retrieves the image from a registry/repository
func (i *containerdImage) Pull(ctx context.Context) error {
	if i.backend.client == nil {
		return fmt.Errorf("containerd client not initialized")
	}

	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)

	_, err := i.backend.client.Pull(ctx, i.name, containerd.WithPullUnpack)
	if err != nil {
		return fmt.Errorf("failed to pull image %s: %w", i.name, err)
	}

	return nil
}

// Exists checks if the image exists locally
func (i *containerdImage) Exists(ctx context.Context) bool {
	if i.backend.client == nil {
		return false
	}

	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)

	image, err := i.backend.client.GetImage(ctx, i.name)
	if err != nil {
		return false
	}

	return image != nil
}

// Remove removes the image from the backend
func (i *containerdImage) Remove(ctx context.Context) error {
	if i.backend.client == nil {
		return fmt.Errorf("containerd client not initialized")
	}

	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)

	imageService := i.backend.client.ImageService()
	err := imageService.Delete(ctx, i.name)
	if err != nil {
		return fmt.Errorf("failed to remove image %s: %w", i.name, err)
	}

	return nil
}

// Name returns the image name/identifier
func (i *containerdImage) Name() string {
	return i.name
}

// Digest returns the image digest
func (i *containerdImage) Digest(ctx context.Context) (string, error) {
	if i.backend.client == nil {
		return "", fmt.Errorf("containerd client not initialized")
	}

	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)

	image, err := i.backend.client.GetImage(ctx, i.name)
	if err != nil {
		return "", fmt.Errorf("failed to get image %s: %w", i.name, err)
	}

	digest := image.Target().Digest.String()
	if strings.HasPrefix(digest, "sha256:") {
		return strings.TrimPrefix(digest, "sha256:"), nil
	}

	return digest, nil
}

// Tags returns all tags for this image
func (i *containerdImage) Tags(ctx context.Context) ([]string, error) {
	if i.backend.client == nil {
		return nil, fmt.Errorf("containerd client not initialized")
	}

	ctx = namespaces.WithNamespace(ctx, i.backend.config.Namespace)

	image, err := i.backend.client.GetImage(ctx, i.name)
	if err != nil {
		return nil, fmt.Errorf("failed to get image %s: %w", i.name, err)
	}

	digest := image.Target().Digest

	imageService := i.backend.client.ImageService()
	allImages, err := imageService.List(ctx)
	if err != nil {
		return []string{i.name}, nil
	}

	var tags []string
	seen := make(map[string]bool)
	for _, img := range allImages {
		if img.Target.Digest == digest {
			name := img.Name
			if !seen[name] {
				tags = append(tags, name)
				seen[name] = true
			}
		}
	}

	if len(tags) == 0 {
		tags = []string{i.name}
	}

	return tags, nil
}
