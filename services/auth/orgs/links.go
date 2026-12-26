package orgs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/samyfodil/musql/boost"

	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/client"
)

// A repository is linked to a project one at a time, the project's main repository
// first. The client installs the webhook and the deploy key at the git host and
// hands auth their secret halves, which auth keeps sealed, each apart, per project
// and repository, so two projects sharing one never touch each other's. A link
// builds nothing until forge proves it. Linking and unlinking take admin in the
// project's space.

var (
	ErrLinked     = errors.New("orgs: the repository is already linked to the project")
	ErrMainLinked = errors.New("orgs: the main repository is unlinked last")
	// ErrNoCredentials is a link no credentials are kept for.
	ErrNoCredentials = client.ErrNoCredentials
)

// Link is a repository linked to a project.
type Link struct {
	Project    string
	Repository string
	Host       string
	Main       bool
	LinkedBy   string
	Linked     int64
	// Proven is when forge proved the link; zero while it is pending.
	Proven int64
	// KeyRefused is when forge found the link's deploy key refused by the git host;
	// zero while the key reads the repository.
	KeyRefused int64
}

// Credentials is where a link's credentials are kept: sealed, apart from the links'
// table, which holds no secret, and each apart from the other, since different
// services need them. Keep replaces both for the link, at the time given, and Drop
// removes both. A read is ErrNoCredentials for a link none are kept for.
type Credentials interface {
	Keep(ctx context.Context, project, repository string, hookSecret []byte, deployKey string, at int64) error
	Drop(ctx context.Context, project, repository string) error
	HookSecret(ctx context.Context, project, repository string) (*authv1.LinkHookSecret, error)
	DeployKey(ctx context.Context, project, repository string) (*authv1.LinkDeployKey, error)
}

// LinkSchema makes the links' table.
var LinkSchema = []string{
	`CREATE TABLE IF NOT EXISTS repository_links (
		project_id TEXT NOT NULL,
		repository TEXT NOT NULL,
		host TEXT NOT NULL,
		main INTEGER NOT NULL,
		linked INTEGER NOT NULL,
		linked_by TEXT NOT NULL,
		proven INTEGER NOT NULL,
		key_refused INTEGER NOT NULL,
		PRIMARY KEY (project_id, repository)
	)`,
	`CREATE INDEX IF NOT EXISTS repository_links_repository ON repository_links (repository)`,
}

// repository is the canonical key a link is kept under.
func repository(key string) (repokey.Key, error) {
	k, err := repokey.Parse("https://" + repokey.Normalise(key))
	if err != nil || k.String() != repokey.Normalise(key) {
		return repokey.Key{}, fmt.Errorf("%w: %q is not a repository key, host/owner/name", ErrInvalid, key)
	}
	return k, nil
}

// projectFor is a project and the role that applies to caller in its space, or
// ErrNotFound when the caller holds none there.
func projectFor(ctx context.Context, q query, caller, projectID string) (Role, error) {
	var orgID, spaceID string
	err := q.QueryRow(ctx, `SELECT s.org_id, s.id FROM projects p JOIN spaces s ON s.id = p.space_id WHERE p.id = ?`, projectID).Scan(&orgID, &spaceID)
	if errors.Is(err, sql.ErrNoRows) {
		return None, ErrNotFound
	}
	if err != nil {
		return None, err
	}
	r, err := applies(ctx, q, orgID, spaceID, caller)
	if err != nil {
		return None, err
	}
	if r == None {
		return None, ErrNotFound
	}
	return r, nil
}

func linksOf(ctx context.Context, q query, projectID string) (int, error) {
	var n int
	err := q.QueryRow(ctx, `SELECT count(*) FROM repository_links WHERE project_id = ?`, projectID).Scan(&n)
	return n, err
}

// linkable says whether caller may link repository to the project, and whether it
// would be the main one.
func linkable(ctx context.Context, q query, caller, projectID, repository string) (main bool, err error) {
	r, err := projectFor(ctx, q, caller, projectID)
	if err != nil {
		return false, err
	}
	if err := atLeast(r, Admin); err != nil {
		return false, err
	}
	var linked int
	if err := q.QueryRow(ctx, `SELECT count(*) FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, repository).Scan(&linked); err != nil {
		return false, err
	}
	if linked > 0 {
		return false, ErrLinked
	}
	n, err := linksOf(ctx, q, projectID)
	return n == 0, err
}

// LinkRepository links repository to a project, keeping its hook secret and deploy
// key. The link is pending until forge proves it.
func (o *Orgs) LinkRepository(ctx context.Context, caller, projectID, key string, hookSecret []byte, deployKey string) (Link, error) {
	k, err := repository(key)
	if err != nil {
		return Link{}, err
	}
	if len(hookSecret) == 0 || deployKey == "" {
		return Link{}, fmt.Errorf("%w: a link carries its webhook's secret and its deploy key", ErrInvalid)
	}
	if ok, err := o.ready(ctx); err != nil {
		return Link{}, err
	} else if !ok {
		return Link{}, ErrNotFound
	}
	// Nothing is kept for a caller who may not link here.
	if _, err := linkable(ctx, o.db, caller, projectID, k.String()); err != nil {
		return Link{}, err
	}
	if err := o.credentials.Keep(ctx, projectID, k.String(), hookSecret, deployKey, o.now()); err != nil {
		return Link{}, err
	}
	out := Link{Project: projectID, Repository: k.String(), Host: k.Host, LinkedBy: caller, Linked: o.now()}
	err = o.write(ctx, func(tx *boost.Tx) error {
		main, err := linkable(ctx, tx, caller, projectID, out.Repository)
		if err != nil {
			return err
		}
		out.Main = main
		_, err = tx.Exec(ctx, `INSERT INTO repository_links (project_id, repository, host, main, linked, linked_by, proven, key_refused) VALUES (?, ?, ?, ?, ?, ?, 0, 0)`,
			out.Project, out.Repository, out.Host, out.Main, out.Linked, out.LinkedBy)
		return err
	})
	return out, err
}

// Import makes a project for caller in a space of orgName, or takes the one of that
// name there, and links it each repository not linked to it yet, the first its main
// repository once none is. Nothing is kept for an imported link: no webhook reaches
// the cloud, and its repositories are cloned without a deploy key.
func (o *Orgs) Import(ctx context.Context, caller, orgName, spaceName, projectName string, repositories ...string) (Project, error) {
	if len(repositories) == 0 {
		return Project{}, fmt.Errorf("%w: a project is imported from its main repository", ErrInvalid)
	}
	keys := make([]repokey.Key, 0, len(repositories))
	for _, r := range repositories {
		k, err := repository(r)
		if err != nil {
			return Project{}, err
		}
		keys = append(keys, k)
	}
	p, err := o.CreateProject(ctx, caller, orgName, spaceName, projectName)
	if errors.Is(err, ErrTaken) {
		p, err = o.Project(ctx, caller, ProjectRef{Org: orgName, Space: spaceName, Name: projectName})
	}
	if err != nil {
		return Project{}, err
	}
	err = o.write(ctx, func(tx *boost.Tx) error {
		for _, k := range keys {
			main, err := linkable(ctx, tx, caller, p.ID, k.String())
			if errors.Is(err, ErrLinked) {
				continue
			}
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO repository_links (project_id, repository, host, main, linked, linked_by, proven, key_refused) VALUES (?, ?, ?, ?, ?, ?, 0, 0)`,
				p.ID, k.String(), k.Host, main, o.now(), caller); err != nil {
				return err
			}
		}
		return nil
	})
	return p, err
}

// Prove marks a link proven, as forge does once it has seen the repository is the
// linker's to link. A link proven already keeps the time it was; one there is not
// is ErrNotFound.
func (o *Orgs) Prove(ctx context.Context, projectID, key string) error {
	k, err := repository(key)
	if err != nil {
		return err
	}
	return o.write(ctx, func(tx *boost.Tx) error {
		var proven int64
		err := tx.QueryRow(ctx, `SELECT proven FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, k.String()).Scan(&proven)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil || proven != 0:
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE repository_links SET proven = ? WHERE project_id = ? AND repository = ?`, o.now(), projectID, k.String())
		return err
	})
}

// KeyRead records what forge found reading a link's repository with its deploy key:
// a refusal keeps the time it was first found, a read clears it. One there is not is
// ErrNotFound.
func (o *Orgs) KeyRead(ctx context.Context, projectID, key string, refused bool) error {
	k, err := repository(key)
	if err != nil {
		return err
	}
	return o.write(ctx, func(tx *boost.Tx) error {
		var since int64
		err := tx.QueryRow(ctx, `SELECT key_refused FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, k.String()).Scan(&since)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil || (since != 0) == refused:
			return err
		}
		if refused {
			since = o.now()
		} else {
			since = 0
		}
		_, err = tx.Exec(ctx, `UPDATE repository_links SET key_refused = ? WHERE project_id = ? AND repository = ?`, since, projectID, k.String())
		return err
	})
}

// unlinkable says whether caller may unlink repository from the project: the main
// repository goes last.
func unlinkable(ctx context.Context, q query, caller, projectID, repository string) error {
	r, err := projectFor(ctx, q, caller, projectID)
	if err != nil {
		return err
	}
	if err := atLeast(r, Admin); err != nil {
		return err
	}
	var main bool
	err = q.QueryRow(ctx, `SELECT main FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, repository).Scan(&main)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil || !main {
		return err
	}
	n, err := linksOf(ctx, q, projectID)
	if err != nil {
		return err
	}
	if n > 1 {
		return ErrMainLinked
	}
	return nil
}

// UnlinkRepository removes a link and its credentials.
func (o *Orgs) UnlinkRepository(ctx context.Context, caller, projectID, key string) error {
	k, err := repository(key)
	if err != nil {
		return err
	}
	if ok, err := o.ready(ctx); err != nil {
		return err
	} else if !ok {
		return ErrNotFound
	}
	if err := unlinkable(ctx, o.db, caller, projectID, k.String()); err != nil {
		return err
	}
	// The credentials go first: a link left without them fails as unlinked would,
	// and unlinking it again finishes the job.
	if err := o.credentials.Drop(ctx, projectID, k.String()); err != nil {
		return err
	}
	return o.write(ctx, func(tx *boost.Tx) error {
		if err := unlinkable(ctx, tx, caller, projectID, k.String()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, k.String())
		return err
	})
}

// Links is a project's links, the main repository first, for a caller who may see
// the project.
func (o *Orgs) Links(ctx context.Context, caller, projectID string) ([]Link, error) {
	if ok, err := o.ready(ctx); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrNotFound
	}
	if _, err := projectFor(ctx, o.db, caller, projectID); err != nil {
		return nil, err
	}
	return o.scanLinks(ctx, `project_id = ?`, projectID)
}

// RoleOn is user's role on a project, for the cloud's own services: ErrNotFound when
// they hold none, or there is no such project.
func (o *Orgs) RoleOn(ctx context.Context, projectID, user string) (Role, error) {
	if ok, err := o.ready(ctx); err != nil {
		return None, err
	} else if !ok {
		return None, ErrNotFound
	}
	return projectFor(ctx, o.db, user, projectID)
}

// NamesOf is a project's name and its org's, for the cloud's own services: what its
// generated names are spelled with.
func (o *Orgs) NamesOf(ctx context.Context, projectID string) (org, project string, err error) {
	if ok, err := o.ready(ctx); err != nil {
		return "", "", err
	} else if !ok {
		return "", "", ErrNotFound
	}
	err = o.db.QueryRow(ctx, `SELECT o.name, p.name FROM projects p JOIN spaces s ON s.id = p.space_id JOIN orgs o ON o.id = s.org_id WHERE p.id = ?`, projectID).Scan(&org, &project)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return org, project, err
}

// LinksOf is the links of a project, of a repository, or every one when neither is
// named, for the cloud's own services.
func (o *Orgs) LinksOf(ctx context.Context, projectID, key string) ([]Link, error) {
	where, args := `1 = 1`, []any{}
	if projectID != "" {
		where, args = where+` AND project_id = ?`, append(args, projectID)
	}
	if key != "" {
		k, err := repository(key)
		if err != nil {
			return nil, err
		}
		where, args = where+` AND repository = ?`, append(args, k.String())
	}
	if ok, err := o.ready(ctx); err != nil || !ok {
		return nil, err
	}
	return o.scanLinks(ctx, where, args...)
}

func (o *Orgs) scanLinks(ctx context.Context, where string, args ...any) ([]Link, error) {
	rows, err := o.db.Query(ctx, `SELECT project_id, repository, host, main, linked_by, linked, proven, key_refused FROM repository_links WHERE `+where+` ORDER BY project_id, main DESC, repository`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.Project, &l.Repository, &l.Host, &l.Main, &l.LinkedBy, &l.Linked, &l.Proven, &l.KeyRefused); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
