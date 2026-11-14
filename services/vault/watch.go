package vault

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	vaultv2 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2"
	"github.com/taubyte/tau/pkg/secrets/kvstore"
)

// The headers a Get binds with: the session it is sent with, and the answer's mark
// that it was bound. A Get without them is answered and kept by nobody.
const (
	sessionHeader = "Tau-Vault-Session"
	boundHeader   = "Tau-Vault-Bound"
)

const (
	// defaultBeat is how often a quiet session says it is there.
	defaultBeat = 10 * time.Second
	// maxBound is how many secrets one session holds bound at once.
	maxBound = 1 << 16
)

// watches is the vault's half of its readers' caches: a session per reader, and an
// index from each secret to the sessions it is bound to. A binding fires once: a
// change names the secret on its sessions and releases it.
type watches struct {
	beat time.Duration

	mu       sync.Mutex
	sessions map[string]*session
	bound    map[string]map[*session]bool
}

func newWatches(beat time.Duration) *watches {
	return &watches{beat: beat, sessions: map[string]*session{}, bound: map[string]map[*session]bool{}}
}

// session is one reader's: the secrets bound to it, and the ones changed since it
// was last told.
type session struct {
	id string

	mu      sync.Mutex
	held    map[string]*vaultv2.Ref
	changed map[string]*vaultv2.Ref
	wake    chan struct{}
}

func (w *watches) open() (*session, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	s := &session{id: hex.EncodeToString(raw), held: map[string]*vaultv2.Ref{}, changed: map[string]*vaultv2.Ref{}, wake: make(chan struct{}, 1)}
	w.mu.Lock()
	w.sessions[s.id] = s
	w.mu.Unlock()
	return s, nil
}

// close ends a session and releases everything bound to it.
func (w *watches) close(s *session) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.sessions, s.id)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.held {
		delete(w.bound[key], s)
		if len(w.bound[key]) == 0 {
			delete(w.bound, key)
		}
	}
	clear(s.held)
}

// bind ties ref to the session named id. It is false when there is no such session
// or it holds all it may, and the answer is then kept by nobody.
func (w *watches) bind(id string, ref *vaultv2.Ref) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, ok := w.sessions[id]
	if !ok {
		return false
	}
	key := refKey(ref)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.held[key]; !held && len(s.held) >= maxBound {
		return false
	}
	s.held[key] = ref
	if w.bound[key] == nil {
		w.bound[key] = map[*session]bool{}
	}
	w.bound[key][s] = true
	return true
}

// fire names ref on every session it is bound to, and releases it from them.
func (w *watches) fire(ref *vaultv2.Ref) {
	key := refKey(ref)
	w.mu.Lock()
	defer w.mu.Unlock()
	for s := range w.bound[key] {
		s.mu.Lock()
		delete(s.held, key)
		s.changed[key] = ref
		s.mu.Unlock()
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	delete(w.bound, key)
}

// take is what changed since the session was last told.
func (s *session) take() []*vaultv2.Ref {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*vaultv2.Ref, 0, len(s.changed))
	for _, ref := range s.changed {
		out = append(out, ref)
	}
	clear(s.changed)
	return out
}

// Put and Delete hear every change the vault's database commits, written here or
// merged from another vault node: either way, a reader holding the secret is told.
func (w *watches) Put(key string, _ []byte) { w.changedAt(key) }
func (w *watches) Delete(key string)        { w.changedAt(key) }

// changedAt fires the secret a database key is an entry of.
func (w *watches) changedAt(key string) {
	if ref, ok := refOfEntry(key); ok {
		w.fire(ref)
	}
}

// refKey is the name a secret is kept under: <project>/<environment>/<name>.
func refKey(ref *vaultv2.Ref) string {
	return ref.GetProject() + "/" + ref.GetEnvironment() + "/" + ref.GetName()
}

// refOfEntry is the secret a database key is an entry of.
func refOfEntry(key string) (*vaultv2.Ref, bool) {
	name, ok := kvstore.NameOf(key)
	if !ok {
		return nil, false
	}
	parts := strings.Split(name, "/")
	if len(parts) != 3 {
		return nil, false
	}
	return &vaultv2.Ref{Project: parts[0], Environment: parts[1], Name: parts[2]}, true
}
