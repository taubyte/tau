// Package linkcreds names where auth keeps a link's credentials among its sealed
// secrets, so the name is the same however a repository is spelled.
//
// The credentials are the developer's: `tau link` generates a webhook secret and a
// deploy key locally, installs the public halves on the forge with the developer's
// token, and hands the private halves to auth with the link, which keeps them (D54).
// The cloud generates neither and holds no forge token. plm verifies pushes with the
// hook secret; a builder clones with the deploy key; both read them from auth over
// p2p (LinkService.Credentials).
//
//	links/<project>/<sha256 hex of the normalised repository key>
//
// A repository key may hold several segments, so the name carries a digest of it.
package linkcreds

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/taubyte/tau/pkg/git/repokey"
)

// Prefix is what every link's name starts with.
const Prefix = "links/"

// Name is the secret one link's credentials are kept as.
func Name(project, repository string) string {
	sum := sha256.Sum256([]byte(repokey.Normalise(repository)))
	return Prefix + project + "/" + hex.EncodeToString(sum[:])
}
