package peer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ipfs/go-datastore"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/core/routing"
	"github.com/taubyte/tau/pkg/pebbleds"
)

// scopeCache is the one block cache every scope of a node reads through: what a
// node's single store had to itself before services kept stores of their own.
const scopeCache = 64 << 20

// scope is the node as one thing running on it sees it: the node's host, gossip,
// routing and discovery, over a datastore and a DAG of its own. The datastore is kept
// under <root>/<name>, and its blocks are exchanged on a bitswap of its own,
// /tau/<name>, so no block of one scope is asked for or served on another's.
type scope struct {
	*node
	name  string
	store *pebbleds.Store
	dag   lazyDAG
}

// Scope is the node as name sees it. Asked for name again, the node hands the same
// scope; it closes them all with itself.
func (p *node) Scope(name string) (Node, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		return nil, fmt.Errorf("peer: %q cannot name a scope: it is a directory under the node's root", name)
	}
	p.scopesMu.Lock()
	defer p.scopesMu.Unlock()
	if p.closed.Load() {
		return nil, errorClosed
	}
	if s, ok := p.scopes[name]; ok {
		return s, nil
	}
	dir := filepath.Join(p.repo_path, name, "datastore")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("peer: making %s's datastore directory: %w", name, err)
	}
	if p.cache == nil {
		p.cache = pebble.NewCache(scopeCache)
	}
	store, err := pebbleds.Open(dir, pebbleds.WithPebbleOptions(&pebble.Options{Cache: p.cache}))
	if err != nil {
		return nil, fmt.Errorf("peer: opening %s's datastore: %w", name, err)
	}
	if p.scopes == nil {
		p.scopes = map[string]*scope{}
	}
	s := &scope{node: p, name: name, store: store}
	p.scopes[name] = s
	return s, nil
}

func (s *scope) Store() datastore.Batching { return s.store }

func (s *scope) DAG() (*DAGService, error) {
	if s.closed.Load() {
		return nil, errorClosed
	}
	return s.dag.open(s.ctx, s.store, s.host, s.dht, protocol.ID("/tau/"+s.name))
}

// close closes the DAG before the store it reads.
func (s *scope) close() error {
	dagErr := s.dag.close()
	return errors.Join(dagErr, s.store.Close())
}

// closeScopes closes every scope the node handed out; Scope hands out none after.
func (p *node) closeScopes() error {
	p.scopesMu.Lock()
	defer p.scopesMu.Unlock()
	var errs []error
	for name, s := range p.scopes {
		if err := s.close(); err != nil {
			errs = append(errs, fmt.Errorf("closing %s's scope failed: %w", name, err))
		}
	}
	p.scopes = nil
	return errors.Join(errs...)
}

// lazyDAG is a DAG service made on its first use: a node, or a scope of it, that
// never keeps a block runs no bitswap.
type lazyDAG struct {
	once sync.Once
	dag  *DAGService
	err  error
}

func (l *lazyDAG) open(ctx context.Context, store datastore.Batching, h host.Host, r routing.Routing, prefix protocol.ID) (*DAGService, error) {
	l.once.Do(func() { l.dag, l.err = newDAG(ctx, store, h, r, prefix) })
	return l.dag, l.err
}

// close closes the DAG service if one was made, and lets none be made after.
func (l *lazyDAG) close() error {
	l.once.Do(func() { l.err = errorClosed })
	if l.dag == nil {
		return nil
	}
	return l.dag.Close()
}
