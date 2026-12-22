package forge

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	githost "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/git/repokey"
)

// registry answers forge's git-host questions through pkg/clients/git: whether a
// delivery is genuine and what it means, and the hosts' push feeds. The git host
// is the repository key's host in the registry, so none is named here.
// Verification uses only the repository's scheme and secret, never a credential.
type registry struct{ forges *githost.Registry }

var (
	_ Deliveries = registry{}
	_ Streams    = registry{}
)

// Verify turns a delivery into the push it proves, under the hook's stored scheme
// and secret:
//
//   - verification fails, or names another repository -> ErrUnverified
//   - another event (a ping) -> ErrNotAPush
//   - a push deleting its ref -> ErrRefDeleted
//   - a hook this cloud cannot check -> the error itself
//   - anything else (genuine, no usable push) -> ErrMalformed
func (r registry) Verify(hook Hook, header http.Header, body []byte) (Push, error) {
	if len(hook.Repositories) == 0 {
		return Push{}, fmt.Errorf("forge: project %q has no repositories to verify a push for", hook.Project)
	}

	// Each repository is tried under its own secret, so a delivery verifies only as
	// a push to the repository whose secret signed it.
	last := fmt.Errorf("%w: project %q has no repository with a hook secret", ErrUnverified, hook.Project)
	for _, repo := range hook.Repositories {
		if len(repo.Secret) == 0 {
			continue
		}
		key, err := repokey.Parse("https://" + repo.Key)
		if err != nil {
			last = fmt.Errorf("forge: project %q names no repository %q: %w", hook.Project, repo.Key, err)
			continue
		}
		push, err := r.verifyOne(key, repo.Secret, header, body)
		if !errors.Is(err, ErrUnverified) {
			return push, err
		}
		last = err
	}
	return Push{}, last
}

func (r registry) verifyOne(key repokey.Key, secret []byte, header http.Header, body []byte) (Push, error) {
	// The scheme is the forge driver's, the same one RegisterPushHook stamped.
	var scheme githost.Scheme
	if driver, err := r.forges.Driver(key.Host); err == nil {
		if sig, ok := driver.(githost.Signatures); ok {
			scheme = sig.Scheme()
		}
	}
	push, err := r.forges.VerifyPush(githost.Hook{
		Key:    key,
		Scheme: scheme,
		Secret: githost.SecretFrom(secret),
	}, githost.Delivery{Header: header, Body: body})

	var (
		unverified    *githost.VerificationError
		noDriver      *githost.NoDriverError
		unsupported   *githost.UnsupportedError
		unaddressable *githost.UnaddressableError
	)
	signed := Push{Repository: key.String()}
	switch {
	case err == nil:
		return Push{Repository: push.Key.String(), Ref: push.Ref, Commit: push.Commit}, nil
	case errors.As(err, &unverified):
		return Push{}, fmt.Errorf("%w: %v", ErrUnverified, err)
	case errors.Is(err, githost.ErrNotAPush):
		return signed, ErrNotAPush
	case errors.Is(err, githost.ErrRefDeleted):
		return signed, ErrRefDeleted
	case errors.As(err, &noDriver), errors.As(err, &unsupported), errors.As(err, &unaddressable):
		return Push{}, fmt.Errorf("forge: %w", err)
	}
	return signed, fmt.Errorf("%w: %v", ErrMalformed, err)
}

// Hosts is every git host with an event feed.
func (r registry) Hosts() []string { return r.forges.EventHosts() }

// Stream holds one subscription to host's feed. Each push has already been checked
// by pkg/clients/git the way a verified delivery's is.
func (r registry) Stream(ctx context.Context, host string, ready func(), emit func(Push, error)) error {
	return r.forges.StreamPushes(ctx, host, ready, func(p githost.Push, err error) {
		emit(toPush(p), err)
	})
}

// Heads is one repository's branch heads.
func (r registry) Heads(ctx context.Context, repository string) ([]Push, error) {
	key, err := repokey.Parse("https://" + repository)
	if err != nil {
		return nil, fmt.Errorf("forge: %q names no repository: %w", repository, err)
	}
	heads, err := r.forges.Heads(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("forge: %w", err)
	}
	out := make([]Push, 0, len(heads))
	for _, p := range heads {
		out = append(out, toPush(p))
	}
	return out, nil
}

func toPush(p githost.Push) Push {
	if p.Key.Host == "" {
		return Push{}
	}
	return Push{Repository: p.Key.String(), Ref: p.Ref, Commit: p.Commit}
}
