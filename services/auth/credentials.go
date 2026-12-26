package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// credentials.go is a link's credentials. They are the developer's: `tau link`
// generates a webhook secret and a deploy key locally, installs the public halves at
// the git host with the developer's token, and hands the private halves to auth with
// the link. The cloud generates neither and holds no forge token.
//
// auth keeps the two sealed among its secrets, each a secret of its own, since
// different services need them: forge verifies a webhook with the hook secret, and
// forge and a builder read the repository with the deploy key. Each reads its own
// over p2p, through auth's client.
//
//	links/<project>/<sha256 hex of the normalised repository key>/hook-secret
//	links/<project>/<sha256 hex of the normalised repository key>/deploy-key
//
// A repository key may hold several segments, so the name carries a digest of it.

// ErrNoCredentials is a link auth keeps no credentials for.
var ErrNoCredentials = client.ErrNoCredentials

// linksPrefix is what every link's credentials are named under.
const linksPrefix = "links/"

// The credentials a link keeps, each under the link's name.
const (
	hookSecretPart = "hook-secret"
	deployKeyPart  = "deploy-key"
)

// credentialName is the secret one of a link's credentials is kept as, the same
// however the repository is spelled.
func credentialName(project, repository, part string) string {
	sum := sha256.Sum256([]byte(repokey.Normalise(repository)))
	return linksPrefix + project + "/" + hex.EncodeToString(sum[:]) + "/" + part
}

// links is where orgs keeps a link's credentials: sealed among auth's secrets. A
// new hook secret for a link carries the one it replaces, for a delivery signed just
// before.
type links struct{ s *keyring.Secrets }

func (l links) Keep(ctx context.Context, project, repository string, hookSecret []byte, deployKey string, at int64) error {
	hook := &authv1.LinkHookSecret{Secret: hookSecret}
	switch old, err := l.HookSecret(ctx, project, repository); {
	case errors.Is(err, ErrNoCredentials):
	case err != nil:
		return err
	case !bytes.Equal(old.GetSecret(), hookSecret):
		hook.Previous, hook.ReplacedAt = old.GetSecret(), at
	default:
		hook.Previous, hook.ReplacedAt = old.GetPrevious(), old.GetReplacedAt()
	}
	if err := l.seal(ctx, credentialName(project, repository, hookSecretPart), hook); err != nil {
		return err
	}
	return l.seal(ctx, credentialName(project, repository, deployKeyPart), &authv1.LinkDeployKey{Key: deployKey})
}

func (l links) seal(ctx context.Context, name string, m codec.Record) error {
	raw, err := m.MarshalVT()
	if err != nil {
		return err
	}
	defer clear(raw)
	return l.s.Set(ctx, linksKey, name, raw)
}

// Drop removes both of a link's credentials.
func (l links) Drop(ctx context.Context, project, repository string) error {
	return errors.Join(
		l.s.Delete(ctx, credentialName(project, repository, hookSecretPart)),
		l.s.Delete(ctx, credentialName(project, repository, deployKeyPart)),
	)
}

func (l links) HookSecret(ctx context.Context, project, repository string) (*authv1.LinkHookSecret, error) {
	rec := new(authv1.LinkHookSecret)
	if err := l.open(ctx, project, repository, hookSecretPart, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func (l links) DeployKey(ctx context.Context, project, repository string) (*authv1.LinkDeployKey, error) {
	rec := new(authv1.LinkDeployKey)
	if err := l.open(ctx, project, repository, deployKeyPart, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func (l links) open(ctx context.Context, project, repository, part string, into codec.Record) error {
	raw, err := l.s.Get(ctx, credentialName(project, repository, part))
	if errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w: %s %s in %s", ErrNoCredentials, part, repository, project)
	}
	if err != nil {
		return err
	}
	defer clear(raw)
	return codec.DecodeNonEmpty(raw, into)
}
