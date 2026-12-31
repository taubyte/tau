package builder

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/ipfs/go-cid"
	ipld "github.com/ipfs/go-ipld-format"
	logging "github.com/ipfs/go-log/v2"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/p2p/peer"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/pkg/filetree"
	registryv1 "github.com/taubyte/tau/pkg/proto/gen/tau/registry/v1"
	registry "github.com/taubyte/tau/services/registry/client"
	storage "github.com/taubyte/tau/services/storage/client"
)

var logger = logging.Logger("tau.builder")

// Recheck is how often a builder asks the registry about what it built and still
// holds, letting go of what the registry answers for.
const Recheck = 10 * time.Minute

// Registry is the registry as a builder asks it: to keep what it built, by the DAG
// it holds, and what an identity resolves to.
type Registry interface {
	Keep(ctx context.Context, id registry.Identity, limits registry.Limits, stored registry.Stored) (registry.Kept, error)
	Resolve(ctx context.Context, id registry.Identity) (registry.Artifact, error)
}

// builtPin is the start of the ref an artifact this builder built is pinned under.
const builtPin = "built/"

// onNode is what this builder built, on its node's DAG until the registry holds it:
// each artifact pinned under its identity. The pin is the only record of it, so a
// builder that restarts still holds what it built, and lets it go once the registry
// answers for it.
type onNode struct {
	node peer.Node
	dag  *peer.DAGService
	pins peer.Pins

	mu sync.Mutex
	// keeping counts the keeps being sent for each artifact, by its pin's ref.
	keeping map[string]int

	stop    context.CancelFunc
	stopped chan struct{}
}

func newOnNode(n peer.Node) (*onNode, error) {
	dag, err := n.DAG()
	if err != nil {
		return nil, fmt.Errorf("builder: its node's DAG: %w", err)
	}
	return &onNode{node: n, dag: dag, pins: n.Pins(), keeping: map[string]int{}}, nil
}

// refOf is the ref id's artifact is pinned under.
func refOf(id registry.Identity) (string, error) {
	if err := id.Valid(); err != nil {
		return "", err
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(registry.WireIdentity(id))
	if err != nil {
		return "", err
	}
	return builtPin + base64.RawURLEncoding.EncodeToString(b), nil
}

// identityOf is the identity a ref names, and whether it is one refOf made.
func identityOf(ref string) (registry.Identity, bool) {
	enc, ok := strings.CutPrefix(ref, builtPin)
	if !ok {
		return registry.Identity{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return registry.Identity{}, false
	}
	var w registryv1.Identity
	if proto.Unmarshal(b, &w) != nil {
		return registry.Identity{}, false
	}
	id, err := registry.IdentityOf(&w)
	return id, err == nil
}

// put writes content to the node's DAG, as the tree of its files when tree says it is
// a tar, and pins it as id's artifact, marked as being kept until done. It answers
// with what a keep names.
func (o *onNode) put(ctx context.Context, id registry.Identity, tree bool, content io.Reader) (registry.Stored, string, error) {
	ref, err := refOf(id)
	if err != nil {
		return registry.Stored{}, "", err
	}
	w := o.pins.Writing(o.dag)
	defer w.Release()
	var root cid.Cid
	if tree {
		root, err = filetree.Add(ctx, w, content)
	} else {
		var nd ipld.Node
		if nd, err = w.AddFile(ctx, content); err == nil {
			root = nd.Cid()
		}
	}
	if err != nil {
		return registry.Stored{}, "", err
	}
	size, err := filetree.Size(ctx, w, root)
	if err != nil {
		return registry.Stored{}, "", err
	}
	o.mu.Lock()
	o.keeping[ref]++
	o.mu.Unlock()
	if err := w.Pin(ctx, ref, root, peer.Tree); err != nil {
		o.done(ref)
		return registry.Stored{}, "", err
	}
	return registry.Stored{CID: root, Size: size, From: o.node.ID()}, ref, nil
}

// done says a keep of ref's artifact is no longer being sent.
func (o *onNode) done(ref string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.keeping[ref]--; o.keeping[ref] <= 0 {
		delete(o.keeping, ref)
	}
}

// kept ends a keep of ref's artifact. settled lets go of it, as the registry holds it
// or never will; otherwise it stays, for a recheck to ask again.
func (o *onNode) kept(ctx context.Context, ref string, root cid.Cid, settled bool) error {
	defer o.done(ref)
	if !settled {
		return nil
	}
	return o.pins.Unpin(context.WithoutCancel(ctx), ref, root)
}

// settle asks the registry about each artifact this builder holds that no keep is
// being sent for, and lets go of those it answers for: one it resolves, to the DAG
// held here or to another build's, and one it never kept. One it cannot answer for
// yet stays until the next recheck.
func (o *onNode) settle(ctx context.Context, reg Registry) error {
	pins, err := o.pins.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range pins {
		id, ok := identityOf(p.Ref)
		if !ok || o.busy(p.Ref) {
			continue
		}
		if _, err := reg.Resolve(ctx, id); err != nil && !errors.Is(err, registry.ErrNotFound) {
			continue
		}
		errs = append(errs, o.pins.Unpin(ctx, p.Ref, p.Cid))
	}
	return errors.Join(errs...)
}

func (o *onNode) busy(ref string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.keeping[ref] > 0
}

// start settles at once and every period until Close.
func (o *onNode) start(reg Registry, every time.Duration) {
	ctx, stop := context.WithCancel(context.Background())
	o.stop, o.stopped = stop, make(chan struct{})
	go func() {
		defer close(o.stopped)
		o.rechecks(ctx, reg, every)
	}()
}

// Close stops the rechecks, once the one going on ends.
func (o *onNode) Close() error {
	if o.stop != nil {
		o.stop()
		<-o.stopped
	}
	return nil
}

func (o *onNode) rechecks(ctx context.Context, reg Registry, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		if err := o.settle(ctx, reg); err != nil && ctx.Err() == nil {
			logger.Warnf("builder: letting go of what the registry holds: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// kept is the two services a builder keeps what a job made in, and what it built,
// held on its node until the registry holds it.
type kept struct {
	logs      *storage.Client
	artifacts Registry
	built     *onNode
}

func (k kept) Put(ctx context.Context, at storage.Address, name string, o storage.Object, content io.Reader) (storage.Version, error) {
	return k.logs.Put(ctx, at, name, o, content)
}

func (k kept) Keep(ctx context.Context, id registry.Identity, limits registry.Limits, content io.Reader) (registry.Kept, error) {
	return k.keep(ctx, id, false, limits, content)
}

func (k kept) KeepTree(ctx context.Context, id registry.Identity, limits registry.Limits, archive io.Reader) (registry.Kept, error) {
	return k.keep(ctx, id, true, limits, archive)
}

// keep holds content here and asks the registry to fetch it. What the registry kept,
// or refused for good, is let go of; what it could not answer for stays held, for a
// recheck to ask about.
func (k kept) keep(ctx context.Context, id registry.Identity, tree bool, limits registry.Limits, content io.Reader) (registry.Kept, error) {
	stored, ref, err := k.built.put(ctx, id, tree, content)
	if err != nil {
		return registry.Kept{}, err
	}
	out, err := k.artifacts.Keep(ctx, id, limits, stored)
	settled := err == nil || !(rpc.Reads{}).Again(err)
	return out, errors.Join(err, k.built.kept(ctx, ref, stored.CID, settled))
}
