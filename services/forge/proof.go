package forge

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gossh "golang.org/x/crypto/ssh"

	githost "github.com/taubyte/tau/pkg/clients/git"
	"github.com/taubyte/tau/pkg/git"
	"github.com/taubyte/tau/pkg/git/repokey"
	auth "github.com/taubyte/tau/services/auth/client"
)

// proof.go proves a link. A link counts once forge has seen its hook
// sign a delivery and read its repository with its deploy key: the client
// installed both with admin on the repository, so both together say the project's
// owner holds it. Until then the link builds nothing and blocks no one.

// A RELINK IS PROVEN THE SAME WAY, by its own new hook and deploy key, while the
// link goes on serving with the ones it has: auth swaps them only then.

// prove is the second half, on a delivery the link's hook signed: its deploy key
// reads the repository, and auth marks the link proven. With relink naming a
// relink's credentials, it is a delivery the relink's hook signed, and the
// relink's deploy key that reads, and auth has those credentials serve. The
// project's hook is then asked again, so the next delivery reads what auth wrote.
func (d *door) prove(ctx context.Context, project, repository, relink string) error {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.CallTimeout)
	defer cancel()

	what := "link"
	if relink != "" {
		what = "relink"
	}
	var deployKey string
	var err error
	if relink == "" {
		deployKey, err = d.links.DeployKey(ctx, project, repository)
	} else {
		deployKey, err = d.links.RelinkDeployKey(ctx, project, repository, relink)
	}
	switch {
	case errors.Is(err, auth.ErrNoCredentials), connect.CodeOf(err) == connect.CodeNotFound:
		// Unlinked, or relinked again, since the hook was read.
		d.cached.drop(project)
		d.log.Infof("hook %s: the %s of %s is gone: %v", project, what, repository, err)
		return errDenied
	case err != nil:
		d.log.Infof("hook %s: reading %s's deploy key: %v", project, repository, err)
		return errUnavailable
	}
	key, err := repokey.Parse("https://" + repository)
	if err != nil {
		d.log.Infof("hook %s: %q names no repository: %v", project, repository, err)
		return errUnconfigured
	}
	if deployKey == "" {
		d.log.Infof("hook %s: %s has no deploy key to prove its %s with", project, repository, what)
		return errKeyRefused
	}
	if _, err := d.reader.Heads(ctx, key, deployKey); err != nil {
		d.log.Infof("hook %s: the deploy key of the %s of %s does not read it: %v", project, what, repository, err)
		return errKeyRefused
	}
	if relink == "" {
		err = d.links.Prove(ctx, project, repository)
	} else {
		err = d.links.ProveRelink(ctx, project, repository, relink)
	}
	if err != nil {
		d.log.Infof("hook %s: proving the %s of %s: %v", project, what, repository, err)
		if connect.CodeOf(err) == connect.CodeNotFound {
			d.cached.drop(project)
			return errDenied
		}
		return errUnavailable
	}
	d.cached.drop(project)
	d.log.Infof("hook %s: proved the %s of %s", project, what, repository)
	return nil
}

// keyReader reads a repository's references over ssh with a deploy key, at the
// address the forge serving its host gives it, and only from a host presenting a
// key pinned for it: a read that accepts any host can be answered by anyone.
type keyReader struct {
	forges *githost.Registry
	pinned map[string][]gossh.PublicKey
}

func (r keyReader) Heads(ctx context.Context, key repokey.Key, deployKey string) ([]Push, error) {
	pinned := r.pinned[key.Host]
	if len(pinned) == 0 {
		return nil, fmt.Errorf("forge: no ssh host key is pinned for %s", key.Host)
	}
	session, err := r.forges.For(key, githost.Anonymous())
	if err != nil {
		return nil, fmt.Errorf("forge: %w", err)
	}
	address, err := session.CloneAddress(key, githost.SSH)
	if err != nil {
		return nil, fmt.Errorf("forge: %w", err)
	}
	if address.SSHAccount == "" {
		return nil, fmt.Errorf("forge: %s is reached by %q, which is not ssh", key, address.URL)
	}
	refs, err := git.ListRemote(ctx, git.URL(address.URL), git.SSHKeyAs(address.SSHAccount, deployKey, pinned))
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		// The key was let in to a repository nothing is pushed to yet, which is what
		// a git host pings a new hook from.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var heads []Push
	for _, ref := range refs {
		if ref.Type() == plumbing.HashReference && ref.Name().IsBranch() {
			heads = append(heads, Push{Repository: key.String(), Ref: ref.Name().String(), Commit: ref.Hash().String()})
		}
	}
	return heads, nil
}
