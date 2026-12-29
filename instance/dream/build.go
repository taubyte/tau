package dream

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/git/repokey"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	"github.com/taubyte/tau/services/auth"
	"github.com/taubyte/tau/services/auth/orgs"
)

// Push is what a cloud builds: a commit of a repository its mirror holds
// (Commit), as a forge's delivery would name it.
type Push struct {
	Repository string
	Ref        string
	Commit     string
}

// Outcome is one project's part of a push once it has ended: its plan, then the job
// of each environment the plan queued, in the plan's order. A push is queued for
// every project its repository belongs to.
type Outcome struct {
	Project      string
	Plan         *plmv1.Job
	Environments []*plmv1.Job
}

// Mirror is the directory this cloud's builders clone every repository from,
// file:// in their configuration: a repository key's folder under it.
func (u *Cloud) Mirror() string { return u.mirror }

// Commit makes dir the newest commit of repository's branch in the mirror, and is
// that commit: what a push of the folder would carry. dir itself is only read. A
// branch the mirror does not hold yet starts from the commit it stands on.
func (u *Cloud) Commit(repository, branch, dir string) (string, error) {
	at, key, err := u.mirrored(repository)
	if err != nil {
		return "", err
	}
	repo, err := gogit.PlainOpen(at)
	if errors.Is(err, gogit.ErrRepositoryNotExists) {
		repo, err = gogit.PlainInitWithOptions(at, &gogit.PlainInitOptions{
			InitOptions: gogit.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName(branch)},
		})
	}
	if err != nil {
		return "", fmt.Errorf("dream: the mirror's %s: %w", key, err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	if err := onBranch(repo, tree, plumbing.NewBranchReferenceName(branch)); err != nil {
		return "", fmt.Errorf("dream: the mirror's %s onto %s: %w", key, branch, err)
	}
	if err := replaceTree(at, dir); err != nil {
		return "", fmt.Errorf("dream: copying %s into the mirror: %w", dir, err)
	}
	if err := tree.AddWithOptions(&gogit.AddOptions{All: true}); err != nil {
		return "", err
	}
	sha, err := tree.Commit("dream: "+filepath.Base(dir), &gogit.CommitOptions{
		AllowEmptyCommits: true,
		Author:            &object.Signature{Name: "dream", Email: "dream@localhost", When: time.Now()},
	})
	if err != nil {
		return "", err
	}
	return sha.String(), nil
}

// Tag tags commit in repository's mirror and is the tag's ref: what a push of the
// tag would carry.
func (u *Cloud) Tag(repository, tag, commit string) (string, error) {
	at, key, err := u.mirrored(repository)
	if err != nil {
		return "", err
	}
	repo, err := gogit.PlainOpen(at)
	if err != nil {
		return "", fmt.Errorf("dream: the mirror's %s: %w", key, err)
	}
	hash := plumbing.NewHash(commit)
	if _, err := repo.CommitObject(hash); err != nil {
		return "", fmt.Errorf("dream: the mirror's %s holds no commit %s: %w", key, commit, err)
	}
	ref := plumbing.NewTagReferenceName(tag)
	if err := repo.Storer.SetReference(plumbing.NewHashReference(ref, hash)); err != nil {
		return "", err
	}
	return ref.String(), nil
}

// mirrored is where the mirror holds repository.
func (u *Cloud) mirrored(repository string) (string, repokey.Key, error) {
	key, err := repokey.Parse("https://" + repository)
	if err != nil {
		return "", repokey.Key{}, fmt.Errorf("dream: %q is not a repository: %w", repository, err)
	}
	return filepath.Join(u.mirror, filepath.FromSlash(key.String())), key, nil
}

// onBranch moves the mirror's worktree onto branch, so its next commit is branch's.
// A mirror with no commit yet points its first at branch.
func onBranch(repo *gogit.Repository, tree *gogit.Worktree, branch plumbing.ReferenceName) error {
	head, err := repo.Head()
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branch))
	}
	if err != nil || head.Name() == branch {
		return err
	}
	_, err = repo.Reference(branch, true)
	create := errors.Is(err, plumbing.ErrReferenceNotFound)
	if err != nil && !create {
		return err
	}
	return tree.Checkout(&gogit.CheckoutOptions{Branch: branch, Create: create, Force: true})
}

// replaceTree makes at's working tree dir's files, its .git kept.
func replaceTree(at, dir string) error {
	files, err := filesOf(dir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(at)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".git" {
			if err := os.RemoveAll(filepath.Join(at, e.Name())); err != nil {
				return err
			}
		}
	}
	for _, rel := range files {
		content, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil {
			return err
		}
		to := filepath.Join(at, rel)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(to, content, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// filesOf is every file under dir, relative to it, outside any .git.
func filesOf(dir string) ([]string, error) {
	var files []string
	err := fs.WalkDir(os.DirFS(dir), ".", func(rel string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == ".git":
			return fs.SkipDir
		case !d.IsDir():
			files = append(files, filepath.FromSlash(rel))
		}
		return nil
	})
	return files, err
}

// nodes is the cloud's nodes, in the order they started.
func (u *Cloud) nodes() []*Node {
	u.runningMu.Lock()
	defer u.runningMu.Unlock()
	out := make([]*Node, 0, len(u.pids))
	for _, pid := range u.pids {
		if n, ok := u.running[pid]; ok {
			out = append(out, n)
		}
	}
	return out
}

// orgsKeeper is a service that keeps the orgs database: auth.
type orgsKeeper interface{ Orgs() *orgs.Server }

// orgs is the orgs database of each node running auth.
func (u *Cloud) orgs() ([]*orgs.Server, error) {
	var out []*orgs.Server
	for _, n := range u.nodes() {
		if k, ok := service.Local[orgsKeeper](n.HostOf(service.Auth), auth.Protocol); ok && k.Orgs() != nil {
			out = append(out, k.Orgs())
		}
	}
	if len(out) == 0 {
		return nil, errors.New("dream: no node runs auth")
	}
	return out, nil
}

// Developer is who dream imports every project as: on a developer's own machine,
// every project is theirs.
const Developer = "dream"

// Import brings in the project named name from its repositories, as a developer
// does on their own machine: auth issues the project its id, and config, the
// repository whose pushes are deploys, and the code repositories are linked to it
// and proven, no forge standing between a developer and their own machine. It
// returns the id once every node running auth reads the links proven, since the
// push that follows may be built, and its artifact granted, on any of them.
func (u *Cloud) Import(ctx context.Context, name, config string, code ...string) (string, error) {
	held, err := u.orgs()
	if err != nil {
		return "", err
	}
	err = written(ctx, held, func(o *orgs.Orgs) error {
		_, err := o.CreateOrg(ctx, Developer, Developer)
		return err
	})
	if err != nil && !errors.Is(err, orgs.ErrTaken) {
		return "", err
	}
	repositories := append([]string{config}, code...)
	var project string
	err = written(ctx, held, func(o *orgs.Orgs) error {
		p, err := o.Import(ctx, Developer, Developer, "", name, repositories...)
		project = p.ID
		return err
	})
	if err != nil {
		return "", err
	}
	for _, repository := range repositories {
		if err := written(ctx, held, func(o *orgs.Orgs) error { return o.Prove(ctx, project, repository) }); err != nil {
			return "", err
		}
	}
	return project, u.Proven(ctx, project, repositories...)
}

// written is one write to the orgs database, made on the node writing it and sent
// again, to whichever node writes it by then, while the database answers it is a
// write to send again: leadership moving, or a group handing its state over.
func written(ctx context.Context, held []*orgs.Server, write func(*orgs.Orgs) error) error {
	for {
		o, err := leading(ctx, held)
		if err != nil {
			return err
		}
		err = write(o)
		if !orgs.Unavailable(err) {
			return err
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// Proven returns once every node running auth reads each of project's repositories
// linked and proven, by Import or by forge, since a push that follows may be
// admitted on any of them.
func (u *Cloud) Proven(ctx context.Context, project string, repositories ...string) error {
	held, err := u.orgs()
	if err != nil {
		return err
	}
	for _, s := range held {
		for !provenOn(ctx, s.Orgs(), project, repositories) {
			if err := pause(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// leading is the orgs database of the node that writes it, once one does.
func leading(ctx context.Context, held []*orgs.Server) (*orgs.Orgs, error) {
	for {
		for _, s := range held {
			if s.Leads() {
				return s.Orgs(), nil
			}
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

// provenOn is whether one node's orgs database has each of project's repositories
// linked and proven.
func provenOn(ctx context.Context, o *orgs.Orgs, project string, repositories []string) bool {
	ls, err := o.LinksOf(ctx, project, "")
	if err != nil {
		return false
	}
	for _, repository := range repositories {
		if !slices.ContainsFunc(ls, func(l orgs.Link) bool { return l.Repository == repokey.Normalise(repository) && l.Proven != 0 }) {
			return false
		}
	}
	return true
}

// linksOf is the proven links a repository is admitted through, one for each
// project it belongs to, or project's alone when one is named: whether it is that
// project's main repository.
func (u *Cloud) linksOf(ctx context.Context, project, repository string) ([]orgs.Link, error) {
	held, err := u.orgs()
	if err != nil {
		return nil, err
	}
	ls, err := held[0].Orgs().LinksOf(ctx, project, repository)
	if err != nil {
		return nil, err
	}
	ls = slices.DeleteFunc(ls, func(l orgs.Link) bool { return l.Proven == 0 })
	if len(ls) == 0 {
		return nil, fmt.Errorf("dream: %s is linked to no project", repository)
	}
	return ls, nil
}
