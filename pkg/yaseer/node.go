package seer

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// child returns a new Query deriving from n via op o, without mutating n.
func (n *Query) child(o op) *Query {
	return &Query{seer: n.seer, parent: n, op: o, errors: n.errors}
}

// queryFromOps rebuilds a linked Query chain from a flat op slice (WAL replay).
func queryFromOps(s *Seer, ops []op) *Query {
	q := &Query{seer: s}
	for _, o := range ops {
		q = q.child(o)
	}
	return q
}

func (n *Query) Set(value interface{}) *Query {
	return n.child(op{kind: kindSet, value: value})
}

func (n *Query) Delete() *Query {
	return n.child(op{kind: kindDelete})
}

// WriteDocument replaces the document name, in the folder the query reaches, with text
// exactly as given. What the document held before is never read, so text mends one
// that does not parse.
func (n *Query) WriteDocument(name string, text []byte) *Query {
	return n.child(op{kind: kindWriteDocument, name: name, value: string(text)})
}

// RemoveDocument removes the document name, in the folder the query reaches, and the
// folder of its name it keeps beside it, without reading either.
func (n *Query) RemoveDocument(name string) *Query {
	return n.child(op{kind: kindWriteDocument, name: name})
}

// result keeps what this query's op resolved to, and is where it is read from.
func (n *Query) result(v yamlNode) *yamlNode {
	n.node = v
	return &n.node
}

// manyGets is how many gets a query lists before it indexes them.
const manyGets = 8

func (n *Query) Get(name string) *Query {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if n.getIndex != nil {
		if q, ok := n.getIndex[name]; ok {
			return q
		}
	} else {
		for q := n.firstGet; q != nil; q = q.nextGet {
			if q.op.name == name {
				return q
			}
		}
	}
	q := n.child(op{kind: kindGetOrCreate, name: name})
	n.gets++
	switch {
	case n.getIndex != nil:
		n.getIndex[name] = q
	case n.gets > manyGets:
		n.getIndex = make(map[string]*Query, n.gets)
		for k := n.firstGet; k != nil; k = k.nextGet {
			n.getIndex[k.op.name] = k
		}
		n.getIndex[name] = q
	default:
		q.nextGet, n.firstGet = n.firstGet, q
	}
	return q
}

// Document reinterprets the last Get as a document boundary: it replaces that op
// with a CreateDocument for the same name, parented to whatever preceded the Get.
func (n *Query) Document() *Query {
	if n.parent == nil {
		// no prior Get to convert
		errs := append(append([]error(nil), n.errors...), errors.New("can't convert root to a document"))
		return &Query{seer: n.seer, parent: n, errors: errs}
	}
	return &Query{
		seer:   n.seer,
		parent: n.parent,
		op:     op{kind: kindCreateDocument, name: n.op.name},
		errors: n.errors,
	}
}

// return a copy of the accumulated errors
func (n *Query) Errors() []error {
	ret := make([]error, len(n.errors))
	copy(ret, n.errors)
	return ret
}

// logicalPath is the sequence of Get/Document names from root to n — the raw
// requested path, without the ".yaml" suffix the resolver appends to documents.
func (n *Query) logicalPath() []string {
	if n.parent == nil {
		return nil
	}
	p := n.parent.logicalPath()
	switch n.op.kind {
	case kindGetOrCreate, kindCreateDocument:
		return append(p, n.op.name)
	default: // Set/Delete contribute no path segment
		return p
	}
}

// opChain linearizes the ops from root to n, in execution order.
func (n *Query) opChain() []op {
	if n.parent == nil {
		return nil
	}
	return append(n.parent.opChain(), n.op)
}

// resolve walks the chain root->n, applying each op to the previous result. Read
// resolutions (write == false) are memoized per node and invalidated by the Seer
// generation counter. Caller must hold seer.lock.
func (n *Query) resolve(write bool) (path string, node *yamlNode, err error) {
	if n.parent == nil {
		return "", nil, nil
	}
	if !write && n.memoValid && n.memoGen == n.seer.gen {
		return n.memoPath, n.memoNode, nil
	}
	ppath, pnode, err := n.parent.resolve(write)
	if err != nil {
		return "", nil, err
	}
	path, node, err = n.op.apply(n, write, ppath, pnode)
	if err != nil {
		return "", nil, err
	}
	if !write {
		n.memoNode, n.memoPath, n.memoGen, n.memoValid = node, path, n.seer.gen, true
	}
	return path, node, nil
}

func (n *Query) Commit() error {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if len(n.errors) > 0 {
		return fmt.Errorf("%d errors preventing commit", len(n.errors))
	}
	if n.seer.parsed != nil {
		return errReadOnly
	}
	// A write mutates yaml.Node trees / the documents map in place; bump the
	// generation before any of that so every read memo taken earlier invalidates,
	// even if a later op in this commit fails partway through.
	n.seer.gen++
	if _, _, err := n.resolve(true); err != nil {
		return fmt.Errorf("committing failed with %s", err.Error())
	}

	// A commit resolves into exactly one document; filePath is its map key.
	if n.filePath != "" {
		n.seer.dirty[n.filePath] = struct{}{}
	}

	// Op-based WAL: persist this commit's ops so a kill before the next Sync()
	// doesn't drop the change. No-op when WAL is disabled (walPath == "").
	if err := n.seer.appendCommitWAL(n.opChain()); err != nil {
		return fmt.Errorf("wal append failed: %w", err)
	}

	return nil
}

// Resolves reports whether the query reaches something to read, a node or a folder,
// without reading it: Value fails for a query that does not.
func (n *Query) Resolves() bool {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if len(n.errors) > 0 {
		return false
	}
	_, _, err := n.resolve(false)
	return err == nil
}

// Identity is which parsed node a query reaches. Two queries with one identity read the
// same node, so seers sharing a Parsed tell an unchanged document by it.
type Identity struct {
	node *yaml.Node
}

// Identity is the node the query reaches, and false when it reaches a folder or
// nothing.
func (n *Query) Identity() (Identity, bool) {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if len(n.errors) > 0 {
		return Identity{}, false
	}
	_, node, err := n.resolve(false)
	if err != nil || node == nil || node.this == nil {
		return Identity{}, false
	}
	return Identity{node: node.this}, true
}

// Reads miss all the time and most callers only ask whether one did, so these errors
// spell their message when it is asked for rather than when they happen.
type missing string

func (m missing) Error() string { return "can not find " + strings.TrimPrefix(string(m), "/") }

type failed struct {
	prefix string
	err    error
}

func (f failed) Error() string { return f.prefix + f.err.Error() }

func (f failed) Unwrap() error { return f.err }

// Keys is the path the query takes inside the document it reaches, from that document's
// root; nil when it reaches no document.
func (n *Query) Keys() []string {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if _, _, err := n.resolve(false); err != nil {
		return nil
	}
	var keys []string
	for q := n; q.parent != nil && q.parent.node.this != nil; q = q.parent {
		keys = append(keys, q.op.name)
	}
	slices.Reverse(keys)
	return keys
}

// Unreadable is the parse error of a document the query passes through, nil when every
// document on its way parses or it reaches none.
func (n *Query) Unreadable() error {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	_, _, err := n.resolve(false)
	var bad *YAMLError
	if errors.As(err, &bad) {
		return bad
	}
	return nil
}

func (n *Query) Value(dst interface{}) error {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if len(n.errors) > 0 {
		return fmt.Errorf("%d errors preventing getting value", len(n.errors))
	}

	path, doc, err := n.resolve(false)
	if err != nil {
		return failed{"Value failed with ", err}
	}

	if doc == nil {
		//let's see if we're looking at a folder
		_path := rooted(path)
		if st, exist := n.seer.fs.Stat(_path); exist == nil && st.IsDir() {
			// it's a folder
			dirFiles, err := n.seer.fs.ReadDir(_path)
			if err != nil {
				return fmt.Errorf("parsing folder `%s` failed with %w", path, err)
			}

			_dst := entries(dirFiles)

			switch idst := dst.(type) {
			case *interface{}:
				*idst = _dst
			case *[]string:
				*idst = _dst
			default:
				return fmt.Errorf("value of a folder can only be mapped to `*[]string` or *interface{} not `%T`", dst)
			}

			return nil
		} else {
			return fmt.Errorf("no data found for %s", path)
		}
	}

	err = doc.this.Decode(dst)
	if err != nil {
		line, column := getNodeLocation(doc.this)
		if doc.filePath != "" {
			if line > 0 && column > 0 {
				return fmt.Errorf("decode(%T) failed in file '%s' at line %d, column %d: %w", dst, doc.filePath, line, column, err)
			} else if line > 0 {
				return fmt.Errorf("decode(%T) failed in file '%s' at line %d: %w", dst, doc.filePath, line, err)
			}
			return fmt.Errorf("decode(%T) failed in file '%s': %w", dst, doc.filePath, err)
		}
		return fmt.Errorf("decode(%T) failed with %w", dst, err)
	}

	return nil
}

func (n *Query) List() ([]string, error) {
	if keys, ok := n.plainKeys(); ok {
		return keys, nil
	}
	var val interface{}
	err := n.Value(&val)
	if err != nil {
		path := "/" + joinPath(n.logicalPath())
		st, statErr := n.seer.fs.Stat(path)
		if statErr == nil && st.IsDir() {
			dirFiles, err := n.seer.fs.ReadDir(path)
			if err != nil {
				return nil, fmt.Errorf("listing directory `%s` failed with %w", path, err)
			}

			return entries(dirFiles), nil
		}
		return nil, failed{"listing keys failed with ", err}
	}

	// Empty value should be returned as nil
	if val == nil {
		return nil, nil
	}

	switch ival := val.(type) {
	case []string:
		return ival, nil
	case map[string]interface{}:
		return mapKeys(ival), nil
	case map[interface{}]interface{}:
		return mapKeys(safeInterfaceToStringKeys(ival)), nil
	case []interface{}:
		out := make([]string, len(ival))
		for i := range ival {
			out[i] = strconv.Itoa(i)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("listing keys failed with %v type(%T) is not a map or a slice", val, val)
	}
}

// Kind is what a query reaches, told without decoding it.
type Kind int

const (
	// Missing is nothing: the query does not resolve.
	Missing Kind = iota
	// Folder is a directory, which Value reads as its entries.
	Folder
	// Null is an empty document or a null value.
	Null
	Scalar
	Sequence
	Mapping
)

// Kind is what the query reaches, through an alias or the document holding it.
func (n *Query) Kind() Kind {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	node, kind := n.reached()
	if node == nil {
		return kind
	}
	switch node.Kind {
	case yaml.MappingNode:
		return Mapping
	case yaml.SequenceNode:
		return Sequence
	case yaml.ScalarNode:
		if node.ShortTag() == "!!null" {
			return Null
		}
		return Scalar
	}
	return Missing
}

// IsMapping reports whether the query reaches a mapping: what Value decodes to a map.
func (n *Query) IsMapping() bool { return n.Kind() == Mapping }

// Text is the query's value when it is a string scalar, which is what Value decodes
// into a string, and false for anything Value would have to convert.
func (n *Query) Text() (string, bool) {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	node, _ := n.reached()
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	return node.Value, true
}

// reached is the node the query resolves to, past aliases and the document wrapping
// it, or the kind of what it reaches when that is no node. Caller holds seer.lock.
func (n *Query) reached() (*yaml.Node, Kind) {
	if len(n.errors) > 0 {
		return nil, Missing
	}
	path, doc, err := n.resolve(false)
	if err != nil {
		return nil, Missing
	}
	if doc == nil || doc.this == nil {
		if st, err := n.seer.fs.Stat(rooted(path)); err == nil && st.IsDir() {
			return nil, Folder
		}
		return nil, Missing
	}
	node := doc.this
	for {
		switch {
		case node.Kind == yaml.DocumentNode && len(node.Content) == 1:
			node = node.Content[0]
		case node.Kind == yaml.DocumentNode || node.Kind == 0:
			// a document holding nothing, or an empty file, which parses to no node
			return nil, Null
		case node.Kind == yaml.AliasNode && node.Alias != nil:
			node = node.Alias
		default:
			return node, Missing
		}
	}
}

// manyKeys is how many keys plainKeys checks for repeats by scanning before it uses a set.
const manyKeys = 16

// plainKeys lists a mapping's keys or a sequence's indexes off the parsed node, without
// decoding what they hold. Only what decoding would list the same way is answered:
// string keys, none twice, no merge, and no alias to follow; anything else is false.
func (n *Query) plainKeys() ([]string, bool) {
	n.seer.lock.Lock()
	defer n.seer.lock.Unlock()
	if len(n.errors) > 0 {
		return nil, false
	}
	_, doc, err := n.resolve(false)
	if err != nil || doc == nil || doc.this == nil {
		return nil, false
	}
	node := doc.this
	if node.Kind == yaml.DocumentNode {
		if len(node.Content) != 1 {
			return nil, false
		}
		node = node.Content[0]
	}
	switch node.Kind {
	case yaml.MappingNode:
		keys := make([]string, 0, len(node.Content)/2)
		var seen map[string]bool
		if cap(keys) > manyKeys {
			seen = make(map[string]bool, cap(keys))
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			k := node.Content[i]
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!str" {
				return nil, false
			}
			if seen != nil {
				if seen[k.Value] {
					return nil, false
				}
				seen[k.Value] = true
			} else if slices.Contains(keys, k.Value) {
				return nil, false
			}
			keys = append(keys, k.Value)
		}
		return keys, true
	case yaml.SequenceNode:
		keys := make([]string, len(node.Content))
		for i := range keys {
			keys[i] = strconv.Itoa(i)
		}
		return keys, true
	case yaml.ScalarNode:
		if node.ShortTag() == "!!null" {
			return nil, true
		}
	}
	return nil, false
}

// Location reports where the resolved value lives. On a failed resolve the
// terminal node has no location, so walk up to the deepest resolved ancestor —
// matching the old replay model where the last successful op's location stuck.
func (n *Query) location() (string, int, int) {
	for q := n; q != nil; q = q.parent {
		if q.filePath != "" || q.line != 0 || q.column != 0 {
			return q.filePath, q.line, q.column
		}
	}
	return "", 0, 0
}

func (n *Query) FilePath() string {
	fp, _, _ := n.location()
	return fp
}

func (n *Query) Line() int {
	_, line, _ := n.location()
	return line
}

func (n *Query) Column() int {
	_, _, col := n.location()
	return col
}

func (n *Query) Location() (filePath string, line int, column int) {
	return n.location()
}
