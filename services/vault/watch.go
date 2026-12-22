package vault

import (
	"errors"

	vaultv1 "github.com/taubyte/tau/pkg/proto/gen/tau/vault/v1"
	"github.com/taubyte/tau/pkg/protocolcache"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// watch.go is what the vault's readers' cache needs of the vault itself. The cache and
// its subscription are pkg/protocolcache: the vault's sessions hear every change its
// database commits, written here or merged from another vault node, so a reader
// caching a secret is told either way.

// storeAnswers is the vault's absence: a secret not set is an answer a reader may
// cache.
type storeAnswers struct{}

func (storeAnswers) Answer(err error) bool { return errors.Is(err, keyring.ErrNotFound) }

// dependsOn is what a read of ref depends on: every entry of the secret.
func dependsOn(ref *vaultv1.Ref) protocolcache.Depends {
	var d protocolcache.Depends
	d.Listed(storeRoot + refKey(ref) + "/")
	return d
}

// refKey is the name a secret is kept under: <project>/<environment>/<name>.
func refKey(ref *vaultv1.Ref) string {
	return ref.GetProject() + "/" + ref.GetEnvironment() + "/" + ref.GetName()
}
