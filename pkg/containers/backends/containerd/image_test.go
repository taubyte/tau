//go:build linux

package containerd

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"testing"

	"github.com/containerd/containerd/content"
	"github.com/containerd/containerd/content/local"
	"github.com/containerd/containerd/images/archive"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
)

func TestASavedImageHoldsOnlyThePlatformAPullFetched(t *testing.T) {
	ctx := context.Background()
	store, err := local.NewStore(t.TempDir())
	require.NoError(t, err)

	here := platforms.DefaultSpec()
	other, ok := alsoRunHere(here)
	if !ok {
		t.Skipf("nothing but %s runs on %s", platforms.Format(here), platforms.Format(here))
	}

	manifest := stored(t, store, ocispec.MediaTypeImageManifest, encoded(t, ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    stored(t, store, ocispec.MediaTypeImageConfig, []byte("{}")),
		Layers:    []ocispec.Descriptor{stored(t, store, ocispec.MediaTypeImageLayer, []byte("layer"))},
	}))
	manifest.Platform = &here
	unfetched := described(ocispec.MediaTypeImageManifest, []byte("a manifest no pull fetched"))
	unfetched.Platform = &other
	index := stored(t, store, ocispec.MediaTypeImageIndex, encoded(t, ocispec.Index{
		MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{unfetched, manifest},
	}))

	err = archive.Export(ctx, store, io.Discard, archive.WithManifest(index), archive.WithPlatform(platforms.Default()))
	require.ErrorIs(t, err, errdefs.ErrNotFound, "the default matcher takes %s too", platforms.Format(other))

	var out bytes.Buffer
	require.NoError(t, archive.Export(ctx, store, &out, exported(index)...))
	names := entries(t, &out)
	require.Contains(t, names, "blobs/sha256/"+manifest.Digest.Encoded())
	require.NotContains(t, names, "blobs/sha256/"+unfetched.Digest.Encoded())
}

// alsoRunHere is a platform the default matcher takes for here that is not here.
func alsoRunHere(here ocispec.Platform) (ocispec.Platform, bool) {
	for _, p := range []ocispec.Platform{
		{OS: here.OS, Architecture: "386"},
		{OS: here.OS, Architecture: "arm", Variant: "v8"},
		{OS: here.OS, Architecture: "arm", Variant: "v7"},
		{OS: here.OS, Architecture: "arm", Variant: "v6"},
		{OS: here.OS, Architecture: "arm", Variant: "v5"},
	} {
		if platforms.Default().Match(p) && !platforms.DefaultStrict().Match(p) {
			return p, true
		}
	}
	return ocispec.Platform{}, false
}

func described(mediaType string, data []byte) ocispec.Descriptor {
	return ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(data), Size: int64(len(data))}
}

func stored(t *testing.T, store content.Store, mediaType string, data []byte) ocispec.Descriptor {
	t.Helper()
	desc := described(mediaType, data)
	require.NoError(t, content.WriteBlob(context.Background(), store, desc.Digest.String(), bytes.NewReader(data), desc))
	return desc
}

func encoded(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	require.NoError(t, err)
	return data
}

func entries(t *testing.T, r io.Reader) []string {
	t.Helper()
	var names []string
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names
		}
		require.NoError(t, err)
		names = append(names, h.Name)
	}
}
