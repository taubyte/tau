package engine

import (
	"sort"
	"strings"
	"sync"

	"github.com/taubyte/tau/pkg/tcc/object"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

// Loads is what engines reading one project share: what each schema node loaded of each
// parsed node. A load reads nothing outside the node its query reaches, so a second
// engine reaching the same parsed node, through seers sharing a yaseer.Parsed, under the
// same schema node and the same reading, would load it to the same object, and takes a
// copy of the first one's instead.
type Loads struct {
	lock sync.Mutex
	kept map[loadKey]object.Object[object.Refrence]
}

func NewLoads() *Loads { return &Loads{kept: map[loadKey]object.Object[object.Refrence]{}} }

type loadKey struct {
	node *Node
	doc  yaseer.Identity
	// read is the binding, the variables' values and the keys the parent claims, spelled.
	read string
}

// take hands over what was kept under key, nil when nothing was; what it hands over is
// the taker's, so it is kept no longer.
func (l *Loads) take(key loadKey) object.Object[object.Refrence] {
	l.lock.Lock()
	defer l.lock.Unlock()
	obj := l.kept[key]
	delete(l.kept, key)
	return obj
}

func (l *Loads) keep(key loadKey, obj object.Object[object.Refrence]) {
	l.lock.Lock()
	defer l.lock.Unlock()
	l.kept[key] = obj
}

// shared is load through w.loads, for a query that reaches a parsed node.
func shared(n *Node, query *yaseer.Query, w walk, claimed []map[string]bool) (object.Object[object.Refrence], error) {
	if w.loads == nil {
		return loadRead(n, query, w, claimed...)
	}
	doc, parsed := query.Identity()
	if !parsed {
		return loadRead(n, query, w, claimed...)
	}
	key := loadKey{node: n, doc: doc, read: w.read + spellClaimed(claimed)}
	if obj := w.loads.take(key); obj != nil {
		return obj, nil
	}
	obj, err := loadRead(n, query, w, claimed...)
	if err == nil {
		w.loads.keep(key, obj.Clone())
	}
	return obj, err
}

// spellReading is a binding and the variables' values as one string.
func spellReading(b Bound, vars Vars) string {
	var s strings.Builder
	for _, name := range sortedBound(b) {
		s.WriteString(name + "=" + b[name] + "\x00")
	}
	for _, v := range vars {
		s.WriteString(v.Name + "\x01" + strings.Join(v.Values, "\x01") + "\x00")
	}
	return s.String()
}

func spellClaimed(claimed []map[string]bool) string {
	if len(claimed) == 0 || len(claimed[0]) == 0 {
		return ""
	}
	keys := make([]string, 0, len(claimed[0]))
	for k := range claimed[0] {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return "\x02" + strings.Join(keys, "\x02")
}
