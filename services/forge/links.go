package forge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	auth "github.com/taubyte/tau/services/auth/client"
)

// linkedHooks is a project's webhook from auth's links: each repository with its
// own secret, pending ones too, since a pending link's ping is what proves it, and
// with a relink's secret, whose hook's ping proves the relink.
type linkedHooks struct{ links Links }

// Hook is ErrNoHook for a project none of whose repositories has a secret kept.
func (l linkedHooks) Hook(ctx context.Context, project string) (Hook, error) {
	ls, err := l.links.Linked(ctx, project, "")
	if err != nil {
		return Hook{}, err
	}
	hook := Hook{Project: project}
	for _, link := range ls {
		rec, err := l.links.HookSecret(ctx, project, link.GetRepository())
		switch {
		case errors.Is(err, auth.ErrNoCredentials):
			continue
		case err != nil:
			return Hook{}, err
		}
		if len(rec.GetSecret()) == 0 {
			continue
		}
		repo := HookRepository{Key: link.GetRepository(), Proven: link.GetProvenUnix() != 0, Secret: rec.GetSecret()}
		if len(rec.GetPrevious()) > 0 {
			repo.Previous, repo.Replaced = rec.GetPrevious(), time.Unix(0, rec.GetReplacedAt())
		}
		if id := link.GetRelink(); id != "" {
			rel, err := l.links.RelinkHookSecret(ctx, project, link.GetRepository(), id)
			switch {
			case errors.Is(err, auth.ErrNoCredentials):
				// Replaced by another relink, or unlinked, since the links were read.
			case err != nil:
				return Hook{}, err
			default:
				repo.Relink, repo.RelinkCredentials = rel.GetSecret(), id
			}
		}
		hook.Repositories = append(hook.Repositories, repo)
	}
	if len(hook.Repositories) == 0 {
		return Hook{}, fmt.Errorf("%w: project %s has no hook secret kept", ErrNoHook, project)
	}
	return hook, nil
}

// proven is every repository of a proven link, once each: what a reconnected
// stream compares heads for.
func proven(ctx context.Context, links Links) ([]string, error) {
	ls, err := links.Linked(ctx, "", "")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range ls {
		if l.GetProvenUnix() != 0 && !slices.Contains(out, l.GetRepository()) {
			out = append(out, l.GetRepository())
		}
	}
	return out, nil
}
