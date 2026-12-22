package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/linkcreds"
	"github.com/taubyte/tau/pkg/proto/codec"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/client"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// credentials.go is a link's credentials: auth keeps them, one sealed record per
// link (linkcreds.Name), and the cloud's own services read them over p2p, through
// auth's client.

// ErrNoCredentials is a link auth keeps no credentials for.
var ErrNoCredentials = client.ErrNoCredentials

// links is where orgs keeps a link's credentials: sealed among auth's secrets. New
// credentials for a link carry the hook secret they replace, for a delivery signed
// just before.
type links struct{ s *keyring.Secrets }

func (l links) Keep(ctx context.Context, project, repository string, hookSecret []byte, deployKey string, at int64) error {
	rec := &authv1.LinkCredentials{HookSecret: hookSecret, DeployKey: deployKey}
	switch old, err := l.Read(ctx, project, repository); {
	case errors.Is(err, ErrNoCredentials):
	case err != nil:
		return err
	case !bytes.Equal(old.GetHookSecret(), hookSecret):
		rec.PreviousHookSecret, rec.ReplacedAt = old.GetHookSecret(), at
	default:
		rec.PreviousHookSecret, rec.ReplacedAt = old.GetPreviousHookSecret(), old.GetReplacedAt()
	}
	raw, err := rec.MarshalVT()
	if err != nil {
		return err
	}
	defer clear(raw)
	return l.s.Set(ctx, linksKey, linkcreds.Name(project, repository), raw)
}

func (l links) Drop(ctx context.Context, project, repository string) error {
	return l.s.Delete(ctx, linkcreds.Name(project, repository))
}

func (l links) Read(ctx context.Context, project, repository string) (*authv1.LinkCredentials, error) {
	raw, err := l.s.Get(ctx, linkcreds.Name(project, repository))
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, fmt.Errorf("%w: %s in %s", ErrNoCredentials, repository, project)
	}
	if err != nil {
		return nil, err
	}
	defer clear(raw)
	rec := new(authv1.LinkCredentials)
	if err := codec.DecodeNonEmpty(raw, rec); err != nil {
		return nil, err
	}
	return rec, nil
}
