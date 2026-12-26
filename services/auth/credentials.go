package auth

import (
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
// Each pair a link is handed is kept under an id of its own, written once and never
// over another, so a relink keeps its pair beside the one serving and the links'
// table alone says which serves:
//
//	links/<project>/<sha256 hex of the normalised repository key>/<id>/hook-secret
//	links/<project>/<sha256 hex of the normalised repository key>/<id>/deploy-key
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
func credentialName(project, repository, id, part string) string {
	sum := sha256.Sum256([]byte(repokey.Normalise(repository)))
	return linksPrefix + project + "/" + hex.EncodeToString(sum[:]) + "/" + id + "/" + part
}

// links is where orgs keeps a link's credentials: sealed among auth's secrets.
type links struct{ s *keyring.Secrets }

func (l links) Keep(ctx context.Context, project, repository, id string, hookSecret []byte, deployKey string) error {
	if err := l.seal(ctx, credentialName(project, repository, id, hookSecretPart), &authv1.LinkHookSecret{Secret: hookSecret}); err != nil {
		return err
	}
	return l.seal(ctx, credentialName(project, repository, id, deployKeyPart), &authv1.LinkDeployKey{Key: deployKey})
}

func (l links) seal(ctx context.Context, name string, m codec.Record) error {
	raw, err := m.MarshalVT()
	if err != nil {
		return err
	}
	defer clear(raw)
	return l.s.Set(ctx, linksKey, name, raw)
}

// Drop removes both credentials id names.
func (l links) Drop(ctx context.Context, project, repository, id string) error {
	return errors.Join(
		l.s.Delete(ctx, credentialName(project, repository, id, hookSecretPart)),
		l.DropDeployKey(ctx, project, repository, id),
	)
}

// DropDeployKey removes the deploy key id names, keeping its hook secret.
func (l links) DropDeployKey(ctx context.Context, project, repository, id string) error {
	return l.s.Delete(ctx, credentialName(project, repository, id, deployKeyPart))
}

func (l links) HookSecret(ctx context.Context, project, repository, id string) ([]byte, error) {
	rec := new(authv1.LinkHookSecret)
	if err := l.open(ctx, project, repository, id, hookSecretPart, rec); err != nil {
		return nil, err
	}
	return rec.GetSecret(), nil
}

func (l links) DeployKey(ctx context.Context, project, repository, id string) (string, error) {
	rec := new(authv1.LinkDeployKey)
	if err := l.open(ctx, project, repository, id, deployKeyPart, rec); err != nil {
		return "", err
	}
	return rec.GetKey(), nil
}

func (l links) open(ctx context.Context, project, repository, id, part string, into codec.Record) error {
	raw, err := l.s.Get(ctx, credentialName(project, repository, id, part))
	if errors.Is(err, keyring.ErrNotFound) {
		return fmt.Errorf("%w: %s %s of %s in %s", ErrNoCredentials, part, id, repository, project)
	}
	if err != nil {
		return err
	}
	defer clear(raw)
	return codec.DecodeNonEmpty(raw, into)
}
