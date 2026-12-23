package git

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"gotest.tools/v3/assert"
)

// tagged is a remote with main at one commit, feature a commit past it, and an
// annotated tag of feature's commit.
type tagged struct {
	url               string
	onMain, onFeature plumbing.Hash
	tag               plumbing.Hash
}

func taggedRemote(t *testing.T) tagged {
	t.Helper()
	bare := t.TempDir()
	main := gogit.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")}
	_, err := gogit.PlainInitWithOptions(bare, &gogit.PlainInitOptions{Bare: true, InitOptions: main})
	assert.NilError(t, err)

	work := t.TempDir()
	repo, err := gogit.PlainInitWithOptions(work, &gogit.PlainInitOptions{InitOptions: main})
	assert.NilError(t, err)
	wt, err := repo.Worktree()
	assert.NilError(t, err)
	sig := &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1700000000, 0)}
	commit := func(file string) plumbing.Hash {
		assert.NilError(t, os.WriteFile(filepath.Join(work, file), []byte(file), 0o644))
		_, err := wt.Add(file)
		assert.NilError(t, err)
		at, err := wt.Commit(file, &gogit.CommitOptions{Author: sig})
		assert.NilError(t, err)
		return at
	}

	var r tagged
	r.onMain = commit("README")
	assert.NilError(t, wt.Checkout(&gogit.CheckoutOptions{Branch: plumbing.NewBranchReferenceName("feature"), Create: true}))
	r.onFeature = commit("FEATURE")
	tag, err := repo.CreateTag("v1", r.onFeature, &gogit.CreateTagOptions{Tagger: sig, Message: "v1"})
	assert.NilError(t, err)
	r.tag = tag.Hash()

	_, err = repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{"file://" + bare}})
	assert.NilError(t, err)
	assert.NilError(t, repo.Push(&gogit.PushOptions{RefSpecs: []config.RefSpec{"refs/heads/*:refs/heads/*", "refs/tags/*:refs/tags/*"}}))
	r.url = "file://" + bare
	return r
}

func TestACloneSaysWhichBranchesHoldACommit(t *testing.T) {
	remote := taggedRemote(t)
	repo, err := New(t.Context(), URL(remote.url), Root(t.TempDir()), Output(io.Discard))
	assert.NilError(t, err)

	clone, ok, err := OpenClone(repo.Dir())
	assert.NilError(t, err)
	assert.Assert(t, ok)

	branches, err := clone.Branches()
	assert.NilError(t, err)
	assert.DeepEqual(t, branches, []string{"feature", "main"})

	for _, c := range []struct {
		branch string
		commit plumbing.Hash
		holds  bool
	}{
		{"main", remote.onMain, true},
		{"main", remote.onFeature, false},
		{"feature", remote.onMain, true},
		{"feature", remote.onFeature, true},
		{"feature", remote.tag, true},
		{"main", remote.tag, false},
		{"nope", remote.onMain, false},
		{"main", plumbing.NewHash("1111111111111111111111111111111111111111"), false},
	} {
		holds, err := clone.Holds(c.branch, c.commit.String())
		assert.NilError(t, err)
		assert.Equal(t, holds, c.holds, "%s holding %s", c.branch, c.commit)
	}

	// A branch of the clone's own, which it was not cloned with, is read as well.
	assert.NilError(t, repo.Repo().Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("local"), remote.onFeature)))
	holds, err := clone.Holds("local", remote.onFeature.String())
	assert.NilError(t, err)
	assert.Assert(t, holds)
}

func TestAnAnnotatedTagIsTheCommitItTags(t *testing.T) {
	remote := taggedRemote(t)
	repo, err := New(t.Context(), URL(remote.url), Root(t.TempDir()), Output(io.Discard))
	assert.NilError(t, err)

	at, err := CommitAt(repo.Repo(), remote.tag)
	assert.NilError(t, err)
	assert.Equal(t, at.Hash, remote.onFeature)

	at, err = CommitAt(repo.Repo(), remote.onMain)
	assert.NilError(t, err)
	assert.Equal(t, at.Hash, remote.onMain)

	_, err = CommitAt(repo.Repo(), plumbing.NewHash("1111111111111111111111111111111111111111"))
	assert.ErrorIs(t, err, plumbing.ErrObjectNotFound)
}

func TestATreeThatIsNoCloneHoldsNothing(t *testing.T) {
	_, ok, err := OpenClone(t.TempDir())
	assert.NilError(t, err)
	assert.Assert(t, !ok)
}
