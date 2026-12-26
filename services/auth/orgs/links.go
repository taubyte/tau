package orgs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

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
//
// Linking a repository linked already relinks it: the client hands over a new
// pair the same way. A pending link takes it at once, its old pair having proved
// nothing. A proven link goes on serving with its old pair, the new one kept beside
// it as its relink, until forge proves the new one as it proves a link; the new
// pair then serves, the old hook secret is kept as the one it replaced, for a
// delivery signed just before, and the old deploy key goes. Each pair is kept under
// an id of its own and never written over, so which serves is the links' table's
// to say, in one transaction.

var (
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
	// Credentials names the pair the link serves with; empty for an imported link.
	Credentials string
	// Relink names the pair a relink handed over, which serves once forge proves it;
	// empty while none waits.
	Relink string
}

// Credentials is where a link's credentials are kept: sealed, apart from the links'
// table, which holds no secret, and each apart from the other, since different
// services need them. Each pair is kept under an id of its own, written once: Keep
// keeps one, Drop removes one, DropDeployKey its deploy key alone. A read is
// ErrNoCredentials for a pair none is kept for.
type Credentials interface {
	Keep(ctx context.Context, project, repository, id string, hookSecret []byte, deployKey string) error
	Drop(ctx context.Context, project, repository, id string) error
	DropDeployKey(ctx context.Context, project, repository, id string) error
	HookSecret(ctx context.Context, project, repository, id string) ([]byte, error)
	DeployKey(ctx context.Context, project, repository, id string) (string, error)
}

// LinkSchema makes the links' table. credentials names the pair a link serves with
// and relink one waiting for forge's proof; previous is the pair credentials
// replaced, at replaced, of which only the hook secret is kept.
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
		credentials TEXT NOT NULL,
		relink TEXT NOT NULL,
		previous TEXT NOT NULL,
		replaced INTEGER NOT NULL,
		PRIMARY KEY (project_id, repository)
	)`,
	`CREATE INDEX IF NOT EXISTS repository_links_repository ON repository_links (repository)`,
}

// linkColumns is a link's row, as linkRow.fields scans it.
const linkColumns = `project_id, repository, host, main, linked_by, linked, proven, key_refused, credentials, relink, previous, replaced`

// linkRow is a link as its row holds it, with the pair the one it serves with
// replaced, and when.
type linkRow struct {
	Link
	previous string
	replaced int64
}

func (r *linkRow) fields() []any {
	return []any{&r.Project, &r.Repository, &r.Host, &r.Main, &r.LinkedBy, &r.Linked, &r.Proven, &r.KeyRefused, &r.Credentials, &r.Relink, &r.previous, &r.replaced}
}

// pairs is every pair the row names, each to go whole.
func (r linkRow) pairs() []stale {
	return []stale{{id: r.Credentials}, {id: r.Relink}, {id: r.previous}}
}

// linkOf is the row of repository's link to the project; ErrNotFound when there is
// none.
func linkOf(ctx context.Context, q query, projectID, repository string) (linkRow, error) {
	var r linkRow
	err := q.QueryRow(ctx, `SELECT `+linkColumns+` FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, repository).Scan(r.fields()...)
	if errors.Is(err, sql.ErrNoRows) {
		return linkRow{}, ErrNotFound
	}
	return r, err
}

// stale is a pair a write left no link serving with: to go whole, or only its
// deploy key, its hook secret kept as the one replaced.
type stale struct {
	id        string
	deployKey bool
}

// drop removes the pairs a write left stale.
func (o *Orgs) drop(ctx context.Context, projectID, repository string, pairs []stale) error {
	var errs []error
	for _, p := range pairs {
		switch {
		case p.id == "":
		case p.deployKey:
			errs = append(errs, o.credentials.DropDeployKey(ctx, projectID, repository, p.id))
		default:
			errs = append(errs, o.credentials.Drop(ctx, projectID, repository, p.id))
		}
	}
	return errors.Join(errs...)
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

// linkable says whether caller may link repository to the project: the link there
// is already, nil when there is none, and whether a new one would be the main one.
func linkable(ctx context.Context, q query, caller, projectID, repository string) (*linkRow, bool, error) {
	r, err := projectFor(ctx, q, caller, projectID)
	if err != nil {
		return nil, false, err
	}
	if err := atLeast(r, Admin); err != nil {
		return nil, false, err
	}
	was, err := linkOf(ctx, q, projectID, repository)
	switch {
	case err == nil:
		return &was, false, nil
	case !errors.Is(err, ErrNotFound):
		return nil, false, err
	}
	n, err := linksOf(ctx, q, projectID)
	return nil, n == 0, err
}

// LinkRepository links repository to a project, keeping its hook secret and deploy
// key. A new link is pending until forge proves it. A repository linked already is
// relinked: a pending link serves with the new pair at once, and a proven one keeps
// it as its relink until forge proves it.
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
	if _, _, err := linkable(ctx, o.db, caller, projectID, k.String()); err != nil {
		return Link{}, err
	}
	id := newID()
	if err := o.credentials.Keep(ctx, projectID, k.String(), id, hookSecret, deployKey); err != nil {
		return Link{}, err
	}
	var (
		out  Link
		gone []stale
	)
	err = o.write(ctx, func(tx *boost.Tx) error {
		gone = nil
		was, main, err := linkable(ctx, tx, caller, projectID, k.String())
		if err != nil {
			return err
		}
		at := o.now()
		switch {
		case was == nil:
			out = Link{Project: projectID, Repository: k.String(), Host: k.Host, Main: main, LinkedBy: caller, Linked: at, Credentials: id}
			_, err = tx.Exec(ctx, `INSERT INTO repository_links (project_id, repository, host, main, linked, linked_by, proven, key_refused, credentials, relink, previous, replaced) VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, '', '', 0)`,
				out.Project, out.Repository, out.Host, out.Main, out.Linked, out.LinkedBy, id)
		case was.Proven == 0:
			out = was.Link
			out.Credentials, out.Relink = id, ""
			gone = []stale{{id: was.previous}, {id: was.Credentials, deployKey: true}, {id: was.Relink}}
			_, err = tx.Exec(ctx, `UPDATE repository_links SET credentials = ?, relink = '', previous = ?, replaced = ? WHERE project_id = ? AND repository = ?`,
				id, was.Credentials, at, projectID, k.String())
		default:
			out = was.Link
			out.Relink = id
			gone = []stale{{id: was.Relink}}
			_, err = tx.Exec(ctx, `UPDATE repository_links SET relink = ? WHERE project_id = ? AND repository = ?`, id, projectID, k.String())
		}
		return err
	})
	if err != nil {
		// No link names the pair kept for it.
		return Link{}, errors.Join(err, o.credentials.Drop(ctx, projectID, k.String(), id))
	}
	return out, o.drop(ctx, projectID, k.String(), gone)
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
			was, main, err := linkable(ctx, tx, caller, p.ID, k.String())
			if err != nil {
				return err
			}
			if was != nil {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO repository_links (project_id, repository, host, main, linked, linked_by, proven, key_refused, credentials, relink, previous, replaced) VALUES (?, ?, ?, ?, ?, ?, 0, 0, '', '', '', 0)`,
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

// ProveRelink has the pair credentials names, a relink's, serve, as forge does once
// it has proven it as it proves a link. The hook secret the link served with is kept
// as the one replaced; its deploy key goes, as does all of the pair it had replaced,
// and the new deploy key, which forge just read with, is not refused. A pair
// serving already proves again as nothing; any other is ErrNotFound.
func (o *Orgs) ProveRelink(ctx context.Context, projectID, key, credentials string) error {
	k, err := repository(key)
	if err != nil {
		return err
	}
	var gone []stale
	err = o.write(ctx, func(tx *boost.Tx) error {
		gone = nil
		was, err := linkOf(ctx, tx, projectID, k.String())
		switch {
		case err != nil:
			return err
		case credentials != "" && was.Credentials == credentials:
			return nil
		case credentials == "" || was.Relink != credentials:
			return fmt.Errorf("%w: no relink of %s waits with credentials %q", ErrNotFound, k, credentials)
		}
		gone = []stale{{id: was.previous}, {id: was.Credentials, deployKey: true}}
		_, err = tx.Exec(ctx, `UPDATE repository_links SET credentials = ?, relink = '', previous = ?, replaced = ?, key_refused = 0 WHERE project_id = ? AND repository = ?`,
			credentials, was.Credentials, o.now(), projectID, k.String())
		return err
	})
	if err != nil {
		return err
	}
	return o.drop(ctx, projectID, k.String(), gone)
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

// UnlinkRepository removes a link and every pair of credentials it names.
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
	was, err := linkOf(ctx, o.db, projectID, k.String())
	if err != nil {
		return err
	}
	// The credentials go first: a link left without them fails as unlinked would,
	// and unlinking it again finishes the job.
	if err := o.drop(ctx, projectID, k.String(), was.pairs()); err != nil {
		return err
	}
	var gone []stale
	err = o.write(ctx, func(tx *boost.Tx) error {
		if err := unlinkable(ctx, tx, caller, projectID, k.String()); err != nil {
			return err
		}
		now, err := linkOf(ctx, tx, projectID, k.String())
		if err != nil {
			return err
		}
		// A relink that landed since names a pair not dropped yet. One landing after
		// this is a link of its own, whose pair nothing here names.
		gone = slices.DeleteFunc(now.pairs(), func(s stale) bool { return slices.Contains(was.pairs(), s) })
		_, err = tx.Exec(ctx, `DELETE FROM repository_links WHERE project_id = ? AND repository = ?`, projectID, k.String())
		return err
	})
	if err != nil {
		return err
	}
	return o.drop(ctx, projectID, k.String(), gone)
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
	rows, err := o.db.Query(ctx, `SELECT `+linkColumns+` FROM repository_links WHERE `+where+` ORDER BY project_id, main DESC, repository`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Link
	for rows.Next() {
		var r linkRow
		if err := rows.Scan(r.fields()...); err != nil {
			return nil, err
		}
		out = append(out, r.Link)
	}
	return out, rows.Err()
}

// named is the pair of a link's credentials a read asks for: the link's canonical
// repository key, the pair's id, and the link's row.
type named struct {
	repository, id string
	row            linkRow
}

// pair is the pair credentials names of repository's link to the project: the one
// it serves with when credentials is empty, otherwise its relink's or the one it
// serves with. Any other, or a link there is not, is ErrNoCredentials.
func (o *Orgs) pair(ctx context.Context, projectID, key, credentials string) (named, error) {
	k, err := repository(key)
	if err != nil {
		return named{}, err
	}
	if ok, err := o.ready(ctx); err != nil {
		return named{}, err
	} else if !ok {
		return named{}, fmt.Errorf("%w: %s in %s", ErrNoCredentials, k, projectID)
	}
	row, err := linkOf(ctx, o.db, projectID, k.String())
	if errors.Is(err, ErrNotFound) {
		return named{}, fmt.Errorf("%w: %s is not linked to %s", ErrNoCredentials, k, projectID)
	}
	if err != nil {
		return named{}, err
	}
	id := row.Credentials
	if credentials != "" {
		if credentials != row.Credentials && credentials != row.Relink {
			return named{}, fmt.Errorf("%w: %s in %s keeps no credentials %q", ErrNoCredentials, k, projectID, credentials)
		}
		id = credentials
	}
	if id == "" {
		return named{}, fmt.Errorf("%w: %s in %s keeps none", ErrNoCredentials, k, projectID)
	}
	return named{repository: k.String(), id: id, row: row}, nil
}

// HookSecret is the webhook secret of a link's pair credentials names (pair). The
// one it serves with comes with the secret it replaced and when, while kept.
func (o *Orgs) HookSecret(ctx context.Context, projectID, key, credentials string) (*authv1.LinkHookSecret, error) {
	n, err := o.pair(ctx, projectID, key, credentials)
	if err != nil {
		return nil, err
	}
	secret, err := o.credentials.HookSecret(ctx, projectID, n.repository, n.id)
	if err != nil {
		return nil, err
	}
	out := &authv1.LinkHookSecret{Secret: secret}
	if n.id != n.row.Credentials || n.row.previous == "" {
		return out, nil
	}
	previous, err := o.credentials.HookSecret(ctx, projectID, n.repository, n.row.previous)
	switch {
	case errors.Is(err, ErrNoCredentials):
	case err != nil:
		return nil, err
	default:
		out.Previous, out.ReplacedAt = previous, n.row.replaced
	}
	return out, nil
}

// DeployKey is the deploy key of a link's pair credentials names (pair).
func (o *Orgs) DeployKey(ctx context.Context, projectID, key, credentials string) (*authv1.LinkDeployKey, error) {
	n, err := o.pair(ctx, projectID, key, credentials)
	if err != nil {
		return nil, err
	}
	k, err := o.credentials.DeployKey(ctx, projectID, n.repository, n.id)
	if err != nil {
		return nil, err
	}
	return &authv1.LinkDeployKey{Key: k}, nil
}
