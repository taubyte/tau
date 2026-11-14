package vault

import (
	"strings"
	"time"

	vaultv2 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2"
	"github.com/taubyte/tau/pkg/secrets/kvstore"
	"github.com/taubyte/tau/pkg/watch"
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

// secret is a secret as a session binds it.
type secret struct{ project, environment, name string }

func secretOf(ref *vaultv2.Ref) secret {
	return secret{ref.GetProject(), ref.GetEnvironment(), ref.GetName()}
}

func (s secret) ref() *vaultv2.Ref {
	return &vaultv2.Ref{Project: s.project, Environment: s.environment, Name: s.name}
}

// watches is the vault's half of its readers' caches, told of every change the
// vault's database commits, written here or merged from another vault node: either
// way, a reader holding the secret is told.
type watches struct{ *watch.Watches[secret] }

func newWatches() *watches { return &watches{watch.New[secret](maxBound)} }

func (w *watches) Put(key string, _ []byte) { w.changedAt(key) }
func (w *watches) Delete(key string)        { w.changedAt(key) }

// changedAt fires the secret a database key is an entry of.
func (w *watches) changedAt(key string) {
	if ref, ok := refOfEntry(key); ok {
		w.Fire(secretOf(ref))
	}
}

// refs is what a session is told changed, as the wire names it.
func refs(changed []secret) []*vaultv2.Ref {
	out := make([]*vaultv2.Ref, len(changed))
	for i, s := range changed {
		out[i] = s.ref()
	}
	return out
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
