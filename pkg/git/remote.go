package git

import (
	"context"
	"errors"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/storage/memory"
)

// ListRemote is the remote's references, read the way a clone with the same
// options would reach it and with nothing fetched.
func ListRemote(ctx context.Context, options ...Option) ([]*plumbing.Reference, error) {
	c := &Repository{ctx: ctx}
	for _, opt := range options {
		if err := opt(c); err != nil {
			return nil, err
		}
	}
	if c.url == "" {
		return nil, errors.New("listing a remote needs its url")
	}
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: git.DefaultRemoteName, URLs: []string{c.url}})
	return remote.ListContext(ctx, &git.ListOptions{Auth: c.auth})
}

// sshUnauthenticated is how x/crypto/ssh says the host let in none of the keys
// offered; it exports no error for it.
const sshUnauthenticated = "ssh: unable to authenticate"

// Refused is whether err is the host turning a credential away: not letting it in,
// or answering that the repository is not there or not the credential's to read,
// which is how a host refuses without saying the repository exists. A host out of
// reach, or one that is not the host pinned, refused nothing.
func Refused(err error) bool {
	return errors.Is(err, transport.ErrAuthenticationRequired) ||
		errors.Is(err, transport.ErrAuthorizationFailed) ||
		errors.Is(err, transport.ErrRepositoryNotFound) ||
		(err != nil && strings.Contains(err.Error(), sshUnauthenticated))
}
