package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/site"
	"github.com/taubyte/tau/pkg/specs"
	manifests "github.com/taubyte/tau/services/manifests/client"
	"github.com/taubyte/tau/services/worker/engine"
)

// files.go serves a package's built files, for a gateway route whose handler is the
// package: a gateway forwards the route to a worker as it forwards any other, and the
// worker reads the package's artifact, unpacks it once and answers from it. Nothing
// runs to read a file.

// DefaultFilesBudget bounds the bytes of package files a worker keeps unpacked at once.
const DefaultFilesBudget = 1 << 30

// Assets is where an artifact's bytes are read.
type Assets interface {
	Read(ctx context.Context, id string) (io.ReadCloser, error)
}

// Compiled reads a deployment's compiled project.
type Compiled interface {
	At(ctx context.Context, at manifests.Deployment) (*specs.Project, manifests.Pointer, error)
}

// packageFiles is a worker's packages' files: which artifact a package's build made,
// where its bytes are, and the artifacts unpacked on this node.
type packageFiles struct {
	projects  Compiled
	artifacts engine.Artifacts
	assets    Assets
	unpacked  *unpacked
}

var _ engine.Files = (*packageFiles)(nil)

// Files answers one request out of the files the build of the package at at made,
// served as the route says.
func (f *packageFiles) Files(ctx context.Context, at engine.Target, serving site.Serving, method, path string) (*invoke.Response, error) {
	deployment := manifests.Deployment{Project: at.Project, Environment: at.Environment}
	proj, p, err := f.projects.At(ctx, deployment)
	if err != nil {
		return nil, err
	}
	_, id, err := proj.Resource(at.Scope, specs.KindPackage, at.Name)
	if err != nil {
		return nil, err
	}
	cid, err := f.artifacts.Artifact(ctx, engine.ArtifactOf(deployment, p, id))
	if errors.Is(err, ErrNotBuilt) {
		// Another worker would find nothing built either.
		return nil, fmt.Errorf("%w: package %s: %w", engine.ErrNoArtifact, at.Name, err)
	}
	if err != nil {
		return nil, err
	}
	served, release, err := f.unpacked.acquire(ctx, cid, func() (io.ReadCloser, error) { return f.assets.Read(ctx, cid) })
	if err != nil {
		return nil, fmt.Errorf("worker: package %s, artifact %s: %w", at.Name, cid, err)
	}
	defer release()
	return served.Serve(serving, method, path), nil
}

// unpacked holds artifacts unpacked on disk, by content id, within a byte budget.
// Content ids never change content, so an entry is never stale, only evicted.
type unpacked struct {
	root   string
	budget int64

	mu   sync.Mutex
	held map[string]*unpackedEntry
	used int64
	tick uint64
}

type unpackedEntry struct {
	ready   chan struct{}
	files   *site.Files
	err     error
	users   int
	last    uint64
	evicted bool
}

func newUnpacked(budget int64) *unpacked {
	return &unpacked{budget: budget, held: map[string]*unpackedEntry{}}
}

// acquire is the artifact's files, unpacked once whoever asks first; release when the
// request is answered.
func (u *unpacked) acquire(ctx context.Context, id string, open func() (io.ReadCloser, error)) (*site.Files, func(), error) {
	u.mu.Lock()
	e, ok := u.held[id]
	if !ok {
		e = &unpackedEntry{ready: make(chan struct{})}
		u.held[id] = e
	}
	e.users++
	u.tick++
	e.last = u.tick
	u.mu.Unlock()

	if !ok {
		e.files, e.err = u.unpack(id, open)
		u.mu.Lock()
		if e.err != nil {
			delete(u.held, id)
		} else {
			u.used += e.files.Size()
			u.evict()
		}
		u.mu.Unlock()
		close(e.ready)
	}

	select {
	case <-e.ready:
	case <-ctx.Done():
		u.release(e)
		return nil, nil, ctx.Err()
	}
	if e.err != nil {
		u.release(e)
		return nil, nil, e.err
	}
	return e.files, func() { u.release(e) }, nil
}

func (u *unpacked) unpack(id string, open func() (io.ReadCloser, error)) (*site.Files, error) {
	content, err := open()
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", id, err)
	}
	defer content.Close()

	u.mu.Lock()
	if u.root == "" {
		if u.root, err = os.MkdirTemp("", "tau-worker-files-"); err != nil {
			u.mu.Unlock()
			return nil, err
		}
	}
	root := u.root
	u.mu.Unlock()

	dir, err := os.MkdirTemp(root, "artifact-")
	if err != nil {
		return nil, err
	}
	files, err := site.Unpack(content, filepath.Join(dir, "files"), site.MaxSize)
	if err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("unpacking %s: %w", id, err)
	}
	return files, nil
}

func (u *unpacked) release(e *unpackedEntry) {
	u.mu.Lock()
	defer u.mu.Unlock()
	e.users--
	if e.evicted && e.users == 0 && e.files != nil {
		e.files.Close()
	}
}

// evict drops the least recently used artifacts no request holds until the rest fit;
// one still in use goes when its last request ends. The caller holds mu.
func (u *unpacked) evict() {
	for u.used > u.budget {
		var oldest string
		var at uint64
		for id, e := range u.held {
			if e.files == nil {
				continue
			}
			if oldest == "" || e.last < at {
				oldest, at = id, e.last
			}
		}
		if oldest == "" {
			return
		}
		e := u.held[oldest]
		delete(u.held, oldest)
		u.used -= e.files.Size()
		e.evicted = true
		if e.users == 0 {
			e.files.Close()
		}
	}
}

// Close removes what was unpacked.
func (u *unpacked) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.root == "" {
		return nil
	}
	return os.RemoveAll(u.root)
}
