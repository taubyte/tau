package vault

import (
	"errors"

	vaultv2 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v2"
	"github.com/taubyte/tau/pkg/protocolcache"
	"github.com/taubyte/tau/pkg/secrets"
)

// watch.go is what the vault's readers' cache needs of the vault itself. The cache and
// its subscription are pkg/protocolcache: the vault's sessions hear every change its
// database commits, written here or merged from another vault node, so a reader
// caching a secret is told either way.

// storeAnswers is the vault's absence: a secret not set is an answer a reader may
// cache.
type storeAnswers struct{}

func (storeAnswers) Answer(err error) bool { return errors.Is(err, secrets.ErrNotFound) }

// dependsOn is what a read of ref depends on: every entry of the secret.
func dependsOn(ref *vaultv2.Ref) protocolcache.Depends {
	var d protocolcache.Depends
	d.Listed(storeRoot + refKey(ref) + "/")
	return d
}

// refKey is the name a secret is kept under: <project>/<environment>/<name>.
func refKey(ref *vaultv2.Ref) string {
	return ref.GetProject() + "/" + ref.GetEnvironment() + "/" + ref.GetName()
}
