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
// own secret, pending ones too, since a pending link's ping is what proves it.
type linkedHooks struct{ links Links }

// Hook is ErrNoHook for a project none of whose repositories has a secret kept.
func (l linkedHooks) Hook(ctx context.Context, project string) (Hook, error) {
	ls, err := l.links.Linked(ctx, project, "")
	if err != nil {
		return Hook{}, err
	}
	hook := Hook{Project: project}
	for _, link := range ls {
		rec, err := l.links.Of(ctx, project, link.GetRepository())
		switch {
		case errors.Is(err, auth.ErrNoCredentials):
			continue
		case err != nil:
			return Hook{}, err
		}
		if len(rec.GetHookSecret()) == 0 {
			continue
		}
		repo := HookRepository{Key: link.GetRepository(), Proven: link.GetProvenUnix() != 0, Secret: rec.GetHookSecret()}
		if len(rec.GetPreviousHookSecret()) > 0 {
			repo.Previous, repo.Replaced = rec.GetPreviousHookSecret(), time.Unix(0, rec.GetReplacedAt())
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
