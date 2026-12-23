package worker

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	registry "github.com/taubyte/tau/services/registry/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// tarball is what services/builder/artifact stores for a directory output.
func tarball(t testing.TB, files map[string]string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	archive := tar.NewWriter(gz)
	for name, body := range files {
		require.NoError(t, archive.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(body))}))
		_, err := archive.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, archive.Close())
	require.NoError(t, gz.Close())
	return out.Bytes()
}

// archives is artifacts held in memory by cid, counting the reads.
type archives struct {
	mu        sync.Mutex
	artifacts map[string][]byte
	gets      int
}

func (a *archives) Read(_ context.Context, id string) (io.ReadCloser, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.gets++
	content, ok := a.artifacts[id]
	if !ok {
		return nil, errors.New("no provider for that cid")
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

// compiledAt is the compiled project of each deployment that can be read.
type compiledAt map[string]*specs.Project

func (c compiledAt) At(_ context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error) {
	p, ok := c[at.String()]
	if !ok {
		return nil, manifests.Pointer{}, manifests.ErrNotPublished
	}
	return p, manifests.Pointer{}, nil
}

// builtAs is the artifact every package's build made, or why there is none.
type builtAs struct {
	cid string
	err error
}

func (b builtAs) Artifact(context.Context, registry.Identity) (string, error) {
	return b.cid, b.err
}

// packageFilesOf is the files of shop/prod's packages, built as built says and read
// from store.
func packageFilesOf(t *testing.T, store *archives, built builtAs) *packageFiles {
	t.Helper()
	proj, err := specs.Load(compiled(t))
	require.NoError(t, err)
	f := &packageFiles{projects: compiledAt{"shop/prod": proj}, artifacts: built, assets: store, unpacked: newUnpacked(DefaultFilesBudget)}
	t.Cleanup(func() { f.unpacked.Close() })
	return f
}

var codePackage = engine.Target{Project: "shop", Environment: "prod", Kind: specs.KindPackage, Name: "code"}

func TestAPackagesFilesAreServedAsTheRouteSays(t *testing.T) {
	store := &archives{artifacts: map[string][]byte{"cid-1": tarball(t, map[string]string{"index.html": "<h1>home</h1>", "app.js": "1"})}}
	f := packageFilesOf(t, store, builtAs{cid: "cid-1"})

	res, err := f.Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/app.js")
	require.NoError(t, err)
	require.Equal(t, "1", string(res.Body))

	// SPA, as the route says: the page's own router renders the path.
	res, err = f.Files(t.Context(), codePackage, site.Serving{Mode: site.ModeSPA}, http.MethodGet, "/orders/42")
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, res.Status)
	require.Equal(t, "<h1>home</h1>", string(res.Body))

	res, err = f.Files(t.Context(), codePackage, site.Serving{}, http.MethodPost, "/")
	require.NoError(t, err)
	require.Equal(t, http.StatusMethodNotAllowed, res.Status)

	require.Equal(t, 1, store.gets, "the artifact is unpacked once, not per request")

	var served engine.Files = answers{files: f}
	res, err = served.Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/app.js")
	require.NoError(t, err)
	require.Equal(t, "1", string(res.Body), "the worker's protocol answers through its packages' files")
}

func TestWhatAPackagesFilesCannotBeServedFrom(t *testing.T) {
	store := &archives{artifacts: map[string][]byte{"cid-1": tarball(t, map[string]string{"a": "a"}), "junk": []byte("not a gzip")}}

	_, err := packageFilesOf(t, store, builtAs{cid: "cid-1"}).Files(t.Context(), engine.Target{Project: "shop", Environment: "staging", Name: "code"}, site.Serving{}, http.MethodGet, "/a")
	require.ErrorIs(t, err, manifests.ErrNotPublished, "a deployment this cloud does not publish")

	_, err = packageFilesOf(t, store, builtAs{cid: "cid-1"}).Files(t.Context(), engine.Target{Project: "shop", Environment: "prod", Name: "nothing"}, site.Serving{}, http.MethodGet, "/a")
	require.ErrorIs(t, err, specs.ErrNotFound, "a package the deployment does not declare")

	_, err = packageFilesOf(t, store, builtAs{err: ErrNotBuilt}).Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/a")
	require.ErrorIs(t, err, engine.ErrNoArtifact, "another worker would find nothing built either")
	require.ErrorIs(t, err, ErrNotBuilt)

	gone := errors.New("plm's records cannot be read")
	_, err = packageFilesOf(t, store, builtAs{err: gone}).Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/a")
	require.ErrorIs(t, err, gone)
	require.NotErrorIs(t, err, engine.ErrNoArtifact)

	_, err = packageFilesOf(t, store, builtAs{cid: "elsewhere"}).Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/a")
	require.ErrorContains(t, err, "no provider for that cid")

	junk := packageFilesOf(t, store, builtAs{cid: "junk"})
	_, err = junk.Files(t.Context(), codePackage, site.Serving{}, http.MethodGet, "/a")
	require.ErrorContains(t, err, "unpacking junk")
	require.Empty(t, junk.unpacked.held, "a failed unpack is not remembered")
}

func TestUnpackedFilesStayWithinTheirBudget(t *testing.T) {
	u := newUnpacked(int64(len("aaaa")))
	t.Cleanup(func() { u.Close() })
	store := &archives{artifacts: map[string][]byte{
		"one": tarball(t, map[string]string{"a": "aaaa"}),
		"two": tarball(t, map[string]string{"b": "bbbb"}),
	}}
	open := func(id string) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return store.Read(t.Context(), id) }
	}

	first, release, err := u.acquire(t.Context(), "one", open("one"))
	require.NoError(t, err)
	held := first.Serve(site.Serving{}, http.MethodGet, "/a")
	require.Equal(t, "aaaa", string(held.Body))

	// Over budget while "one" is still being read: it is dropped from the table, and
	// its files stay until that request ends.
	_, releaseTwo, err := u.acquire(t.Context(), "two", open("two"))
	require.NoError(t, err)
	require.Equal(t, "aaaa", string(first.Serve(site.Serving{}, http.MethodGet, "/a").Body), "a request in flight keeps its files")
	release()
	releaseTwo()
	require.Equal(t, http.StatusNotFound, first.Serve(site.Serving{}, http.MethodGet, "/a").Status, "and they go when it ends")

	_, release, err = u.acquire(t.Context(), "one", open("one"))
	require.NoError(t, err)
	release()
	require.Equal(t, 3, store.gets, "an evicted artifact is unpacked again")

	require.NoError(t, u.Close())
	_, err = os.Stat(u.root)
	require.True(t, os.IsNotExist(err))
}

func TestAWaitThatEndsLeavesTheArtifactToOthers(t *testing.T) {
	u := newUnpacked(DefaultFilesBudget)
	t.Cleanup(func() { u.Close() })
	gate := make(chan struct{})
	store := &archives{artifacts: map[string][]byte{"one": tarball(t, map[string]string{"a": "aaaa"})}}
	opened := make(chan struct{})
	go func() {
		_, release, err := u.acquire(context.Background(), "one", func() (io.ReadCloser, error) {
			close(opened)
			<-gate
			return store.Read(t.Context(), "one")
		})
		if err == nil {
			release()
		}
	}()
	<-opened

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := u.acquire(ctx, "one", nil)
	require.ErrorIs(t, err, context.Canceled)
	close(gate)

	f, release, err := u.acquire(t.Context(), "one", nil)
	require.NoError(t, err)
	defer release()
	require.Equal(t, "aaaa", string(f.Serve(site.Serving{}, http.MethodGet, "/a").Body))
}

func TestTheFilesBudgetIsTheSectionsOrTheDefault(t *testing.T) {
	n, err := New((&testHost{}).as(Worker))
	require.NoError(t, err)
	require.Equal(t, int64(DefaultFilesBudget), n.budget)

	n, err = New((&testHost{cfg: Config{Sections: map[string]any{Worker: map[string]any{"filesBudget": 4096}}}}).as(Worker))
	require.NoError(t, err)
	require.Equal(t, int64(4096), n.budget)

	_, err = New((&testHost{cfg: Config{Sections: map[string]any{Worker: map[string]any{"filesBudget": -1}}}}).as(Worker))
	require.ErrorContains(t, err, "a files budget of nothing unpacks nothing")
}
