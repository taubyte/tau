package git

import (
	"errors"
	"slices"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Clone is a clone on disk, read for where a commit is.
type Clone struct{ repo *git.Repository }

// OpenClone is the clone at dir, and false for a directory that is not one: a tree
// unpacked from an upload holds no history.
func OpenClone(dir string) (Clone, bool, error) {
	repo, err := git.PlainOpen(dir)
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return Clone{}, false, nil
	}
	if err != nil {
		return Clone{}, false, err
	}
	return Clone{repo: repo}, true, nil
}

// Branches is every branch the clone holds, by name: those it was cloned with and
// its own.
func (c Clone) Branches() ([]string, error) {
	refs, err := c.repo.References()
	if err != nil {
		return nil, err
	}
	var out []string
	err = refs.ForEach(func(r *plumbing.Reference) error {
		name := r.Name()
		switch {
		case name.IsBranch():
			out = append(out, name.Short())
		case name.IsRemote() && r.Type() == plumbing.HashReference:
			if _, branch, ok := strings.Cut(name.Short(), "/"); ok {
				out = append(out, branch)
			}
		}
		return nil
	})
	slices.Sort(out)
	return slices.Compact(out), err
}

// Holds is whether commit is in branch's history: the branch as it was cloned, or
// the clone's own when it was cloned with none of that name.
func (c Clone) Holds(branch, commit string) (bool, error) {
	head, err := c.repo.Reference(plumbing.NewRemoteReferenceName(git.DefaultRemoteName, branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		head, err = c.repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	tip, err := c.repo.CommitObject(head.Hash())
	if err != nil {
		return false, err
	}
	at, err := CommitAt(c.repo, plumbing.NewHash(commit))
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return at.IsAncestor(tip)
}

// CommitAt is the commit hash names: that commit, or the one an annotated tag of
// that hash tags, which is what a forge may name for a tag's push.
func CommitAt(repo *git.Repository, hash plumbing.Hash) (*object.Commit, error) {
	at, err := repo.CommitObject(hash)
	if !errors.Is(err, plumbing.ErrObjectNotFound) {
		return at, err
	}
	tag, tagErr := repo.TagObject(hash)
	if tagErr != nil {
		return nil, err
	}
	return tag.Commit()
}
