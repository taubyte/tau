package seer

import (
	"fmt"
	"sync"

	"github.com/taubyte/tau/pkg/fsys"
	"gopkg.in/yaml.v3"
)

type Document any

// Logger is what a Seer reports recovery trouble to. *slog.Logger is one.
type Logger interface {
	Warn(msg string, args ...any)
}

type Seer struct {
	fs        fsys.FS
	lock      sync.Mutex
	documents map[string]*yaml.Node
	// dirty is the set of document paths mutated since the last Sync.
	// Sync only re-encodes and rewrites these, leaving read-only cached
	// documents untouched (both a perf win and so Sync never reformats a
	// file the caller only read).
	dirty map[string]struct{}
	// source is each document's bytes as last read or written, which Sync splices
	// its edits into.
	source map[string][]byte
	// gen is bumped on every write (and on loading a new document) to invalidate
	// stale read-resolution memos held by Query nodes.
	gen uint64
	// walPath is the file (relative to the configured FS root) where
	// Sync() stages a write-ahead log entry before touching data
	// files. Empty disables the on-disk WAL entirely — the default.
	walPath string
	// memwal (WithInMemWAL) records every commit's ops in memory as a replayable
	// op-log — no filesystem, no byte encoding. It survives Sync, so it can be
	// replayed into another Seer (see WAL / ReplayWal): merging a forked, in-memory
	// edit session into its parent without copying files. nil = off.
	memwal *memWAL
	// logger hears what recovery dropped; nil drops it unheard.
	logger Logger
	// parsed, when set, is where documents are parsed and shared from, and the seer
	// only reads (ReadOnly).
	parsed *Parsed
}

// opKind is what an op does. Its value is also the op's code in a WAL frame, so the
// numbers never change.
type opKind byte

const (
	kindGet            opKind = 0
	kindGetOrCreate    opKind = 1
	kindCreateDocument opKind = 2
	kindSet            opKind = 3
	kindDelete         opKind = 4
	kindWriteDocument  opKind = 5
)

type op struct {
	kind  opKind
	name  string
	value any
}

type yamlNode struct {
	parent   *yaml.Node // parent
	prev     *yaml.Node // previous -- genrally contains name
	this     *yaml.Node // node with data
	filePath string     // path to the YAML file this node came from
}

// apply runs the op against what its parent resolved to. write is threaded explicitly
// (not read off the Query) because a Query is immutable and shared across branches —
// the terminal Value/Commit decides it.
func (o op) apply(q *Query, write bool, path string, value *yamlNode) (string, *yamlNode, error) {
	switch o.kind {
	case kindGet, kindGetOrCreate:
		return opGetOrCreate(o, q, write, path, value)
	case kindCreateDocument:
		return opCreateDocument(o, q, write, path, value)
	case kindSet:
		return opSetInYaml(o, q, write, path, value)
	case kindDelete:
		return opDelete(o, q, write, path, value)
	case kindWriteDocument:
		return opWriteDocument(o, q, write, path, value)
	}
	return "", nil, fmt.Errorf("unknown op kind %d", o.kind)
}

// Query is an immutable node in a resolution chain: it holds the op that derives
// it from its parent, never mutating either. Get/Set/Delete/Document return a new
// Query; Value/Commit resolve the chain root->leaf. Sharing a Query across
// branches is safe, which is why Fork() is a no-op.
type Query struct {
	seer   *Seer
	parent *Query // nil for the root query
	op     op     // op linking parent -> this (zero value when parent == nil)
	errors []error

	// memoized READ resolution, invalidated when memoGen != seer.gen.
	// Writes never read or set this. Guarded by seer.lock (via resolve).
	memoNode  *yamlNode
	memoPath  string
	memoGen   uint64
	memoValid bool

	// node is what this query's op last resolved to; ops hand back a pointer to it
	// rather than a node of their own. Guarded by seer.lock.
	node yamlNode

	// location of the value this node resolved to (set during resolve)
	filePath string
	line     int
	column   int

	// gets are the queries Get made from this one, kept so asking for one name twice
	// hands back the query that already resolved it. A short list threads through
	// nextGet, and a map takes over once it grows. Guarded by seer.lock.
	firstGet, nextGet *Query
	gets              int
	getIndex          map[string]*Query
}

type Batch struct {
	queries []*Query
}
