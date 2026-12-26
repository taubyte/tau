// Package mock is auth for tests: its links (Links) and the identities it verifies
// (Identities), which run on a test host or a dream node so a service reaches them
// through the same client it reaches auth through.
package mock

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"github.com/taubyte/tau/pkg/git/repokey"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/orgs"
)

// Links is auth's links in memory, answered as LinkService answers the cloud's own
// services: each link, the role each user holds on a project, and the hook secret
// and the deploy key kept for a link, each apart from the other.
type Links struct {
	mu          sync.RWMutex
	all         []*authv1.RepositoryLink
	roles       map[[2]string]orgs.Role
	hookSecrets map[[2]string]*authv1.LinkHookSecret
	deployKeys  map[[2]string]string
	relinks     map[[2]string]relinked
	names       map[string][2]string
	err         error
	failOn      map[Call]error
	asked       []Ask
	hooksAsked  []Ask
	roled       []string
	reads       []bool
	gate        *Gate
}

// Call is one of the asks LinkService answers, for failing it alone.
type Call int

const (
	AskLinks Call = iota
	AskHookSecret
	AskDeployKey
	AskRole
	AskProve
	AskKeyRead
	AskNamed
	AskProjects
)

// FailOn makes every ask of call err, as auth refusing that call alone; nil answers
// it again.
func (l *Links) FailOn(call Call, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err == nil {
		delete(l.failOn, call)
		return
	}
	l.failOn[call] = err
}

// failing is what an ask of call answers with, nil for its answer; l.mu held.
func (l *Links) failing(call Call) error {
	if l.err != nil {
		return l.err
	}
	return l.failOn[call]
}

// RolesAsked is every role asked for, as "project user", in order.
func (l *Links) RolesAsked() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.roled)
}

// KeyReads is every write saying whether a link's deploy key was refused, in order.
func (l *Links) KeyReads() []bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.reads)
}

// Gate holds the next ask of a link until it is released.
type Gate struct {
	entered, release chan struct{}
}

// Entered is closed once an ask is held.
func (g *Gate) Entered() <-chan struct{} { return g.entered }

// Release lets the held ask through.
func (g *Gate) Release() { close(g.release) }

// Hold holds the next ask of a link until the gate it answers is released, so a test
// can run something while an ask is in flight.
func (l *Links) Hold() *Gate {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.gate = &Gate{entered: make(chan struct{}), release: make(chan struct{})}
	return l.gate
}

// Ask is one ask of the links: of a project's, of a repository's, or of every one
// when neither is named.
type Ask struct{ Project, Repository string }

// Asked is every repository a link was asked about, in order.
func (l *Links) Asked() []string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]string, 0, len(l.asked))
	for _, a := range l.asked {
		out = append(out, a.Repository)
	}
	return out
}

// Asks is every ask of the links, in order.
func (l *Links) Asks() []Ask {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.asked)
}

// NewLinks is links with none in them.
func NewLinks() *Links {
	return &Links{
		roles:       map[[2]string]orgs.Role{},
		hookSecrets: map[[2]string]*authv1.LinkHookSecret{},
		deployKeys:  map[[2]string]string{},
		relinks:     map[[2]string]relinked{},
		names:       map[string][2]string{},
		failOn:      map[Call]error{},
	}
}

// Link links repositories to project, the first its main repository when none is,
// each proven.
func (l *Links) Link(project string, repositories ...string) {
	l.link(project, 1, repositories...)
}

// Pending links repositories to project as Link does, none of them proven.
func (l *Links) Pending(project string, repositories ...string) {
	l.link(project, 0, repositories...)
}

func (l *Links) link(project string, proven int64, repositories ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	main := true
	for _, k := range l.all {
		if k.GetProject() == project && k.GetMain() {
			main = false
		}
	}
	for _, r := range repositories {
		l.all = append(l.all, &authv1.RepositoryLink{Project: project, Repository: repokey.Normalise(r), Main: main, ProvenUnix: proven})
		main = false
	}
}

// Unlink removes the link between project and repository, and a relink of it.
func (l *Links) Unlink(project, repository string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = slices.DeleteFunc(l.all, func(k *authv1.RepositoryLink) bool {
		return k.GetProject() == project && k.GetRepository() == repokey.Normalise(repository)
	})
	delete(l.relinks, [2]string{project, repokey.Normalise(repository)})
}

// Grant gives user role on project.
func (l *Links) Grant(project, user string, role orgs.Role) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roles[[2]string{project, user}] = role
}

// KeepHookSecret keeps a link's webhook secret.
func (l *Links) KeepHookSecret(project, repository string, s *authv1.LinkHookSecret) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hookSecrets[[2]string{project, repokey.Normalise(repository)}] = s
}

// KeepDeployKey keeps a link's deploy key.
func (l *Links) KeepDeployKey(project, repository, key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.deployKeys[[2]string{project, repokey.Normalise(repository)}] = key
}

// relinked is the credentials a relink of a link handed auth, waiting for forge to
// prove them.
type relinked struct {
	credentials string
	hookSecret  []byte
	deployKey   string
}

// Relink has a relink of the link between project and repository wait with
// credentials, its hook secret and deploy key, as auth keeps a proven link's relink.
func (l *Links) Relink(project, repository, credentials string, hookSecret []byte, deployKey string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	at := [2]string{project, repokey.Normalise(repository)}
	if i := l.index(at); i >= 0 {
		k := proto.Clone(l.all[i]).(*authv1.RepositoryLink)
		k.Relink = credentials
		l.all[i] = k
	}
	l.relinks[at] = relinked{credentials: credentials, hookSecret: hookSecret, deployKey: deployKey}
}

// index is where in l.all the link at is, -1 when there is none; l.mu held.
func (l *Links) index(at [2]string) int {
	return slices.IndexFunc(l.all, func(k *authv1.RepositoryLink) bool {
		return k.GetProject() == at[0] && k.GetRepository() == at[1]
	})
}

// HookSecretsAsked is every link a hook secret was asked for, in order.
func (l *Links) HookSecretsAsked() []Ask {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return slices.Clone(l.hooksAsked)
}

// Fail makes every answer err, as an auth no node answers for; nil answers again.
func (l *Links) Fail(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

func (l *Links) Linked(_ context.Context, project, repository string) ([]*authv1.RepositoryLink, error) {
	l.mu.Lock()
	l.asked = append(l.asked, Ask{Project: project, Repository: repository})
	gate := l.gate
	l.gate = nil
	l.mu.Unlock()
	if gate != nil {
		close(gate.entered)
		<-gate.release
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if err := l.failing(AskLinks); err != nil {
		return nil, err
	}
	var out []*authv1.RepositoryLink
	for _, k := range l.all {
		if (project == "" || k.GetProject() == project) && (repository == "" || k.GetRepository() == repokey.Normalise(repository)) {
			out = append(out, k)
		}
	}
	return out, nil
}

// Role is user's role on a project; a NotFound when they hold none.
func (l *Links) Role(_ context.Context, project, user string) (orgs.Role, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roled = append(l.roled, project+" "+user)
	if err := l.failing(AskRole); err != nil {
		return orgs.None, err
	}
	r, ok := l.roles[[2]string{project, user}]
	if !ok {
		return orgs.None, connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
	}
	return r, nil
}

// Name gives project the name name in the org org.
func (l *Links) Name(project, org, name string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.names[project] = [2]string{org, name}
}

// Named is a project's name and its org's; a NotFound for one Name never named.
func (l *Links) Named(_ context.Context, project string) (org, name string, err error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if err := l.failing(AskNamed); err != nil {
		return "", "", err
	}
	n, ok := l.names[project]
	if !ok {
		return "", "", connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
	}
	return n[0], n[1], nil
}

// Projects is every project linked or named, sorted by id, with its names when it
// was named.
func (l *Links) Projects() ([]*authv1.OrgProject, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if err := l.failing(AskProjects); err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, k := range l.all {
		ids[k.GetProject()] = true
	}
	for id := range l.names {
		ids[id] = true
	}
	out := make([]*authv1.OrgProject, 0, len(ids))
	for _, id := range slices.Sorted(maps.Keys(ids)) {
		n := l.names[id]
		out = append(out, &authv1.OrgProject{Id: id, Org: n[0], Name: n[1]})
	}
	return out, nil
}

// Prove marks a link proven, as forge does once it has proven it; a NotFound for
// a link there is none of.
func (l *Links) Prove(_ context.Context, project, repository string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.failing(AskProve); err != nil {
		return err
	}
	for i, k := range l.all {
		if k.GetProject() == project && k.GetRepository() == repokey.Normalise(repository) {
			if k.GetProvenUnix() == 0 {
				proven := proto.Clone(k).(*authv1.RepositoryLink)
				proven.ProvenUnix = 1
				l.all[i] = proven
			}
			return nil
		}
	}
	return connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
}

// ProveRelink has the credentials a relink waits with serve, as auth does once forge
// has proven them: the hook secret served with is kept as the one replaced and the
// deploy key is not refused. Credentials serving already prove as nothing; any other
// is a NotFound.
func (l *Links) ProveRelink(_ context.Context, project, repository, credentials string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.failing(AskProve); err != nil {
		return err
	}
	at := [2]string{project, repokey.Normalise(repository)}
	i := l.index(at)
	r, waits := l.relinks[at]
	switch {
	case i < 0:
		return connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
	case credentials != "" && l.all[i].GetCredentials() == credentials:
		return nil
	case !waits || r.credentials != credentials:
		return connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
	}
	k := proto.Clone(l.all[i]).(*authv1.RepositoryLink)
	k.Credentials, k.Relink, k.KeyRefusedUnix = credentials, "", 0
	l.all[i] = k
	hook := &authv1.LinkHookSecret{Secret: r.hookSecret, ReplacedAt: time.Now().UnixNano()}
	if old, ok := l.hookSecrets[at]; ok {
		hook.Previous = old.GetSecret()
	}
	l.hookSecrets[at], l.deployKeys[at] = hook, r.deployKey
	delete(l.relinks, at)
	return nil
}

// KeyRead records what forge found reading a link's repository with its deploy key,
// as auth does; a NotFound for a link there is none of.
func (l *Links) KeyRead(_ context.Context, project, repository string, refused bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reads = append(l.reads, refused)
	if err := l.failing(AskKeyRead); err != nil {
		return err
	}
	for i, k := range l.all {
		if k.GetProject() == project && k.GetRepository() == repokey.Normalise(repository) {
			if (k.GetKeyRefusedUnix() != 0) != refused {
				read := proto.Clone(k).(*authv1.RepositoryLink)
				read.KeyRefusedUnix = 0
				if refused {
					read.KeyRefusedUnix = 1
				}
				l.all[i] = read
			}
			return nil
		}
	}
	return connect.NewError(connect.CodeNotFound, orgs.ErrNotFound)
}

// KeyRefused is whether a link's deploy key was last found refused.
func (l *Links) KeyRefused(project, repository string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, k := range l.all {
		if k.GetProject() == project && k.GetRepository() == repokey.Normalise(repository) {
			return k.GetKeyRefusedUnix() != 0
		}
	}
	return false
}

// Proven is whether a link is proven.
func (l *Links) Proven(project, repository string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	for _, k := range l.all {
		if k.GetProject() == project && k.GetRepository() == repokey.Normalise(repository) {
			return k.GetProvenUnix() != 0
		}
	}
	return false
}

// HookSecret is a link's webhook secret; orgs.ErrNoCredentials when none is kept.
func (l *Links) HookSecret(_ context.Context, project, repository string) (*authv1.LinkHookSecret, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hooksAsked = append(l.hooksAsked, Ask{Project: project, Repository: repository})
	if err := l.failing(AskHookSecret); err != nil {
		return nil, err
	}
	s, ok := l.hookSecrets[[2]string{project, repokey.Normalise(repository)}]
	if !ok {
		return nil, orgs.ErrNoCredentials
	}
	return s, nil
}

// DeployKey is a link's deploy key; orgs.ErrNoCredentials when none is kept.
func (l *Links) DeployKey(_ context.Context, project, repository string) (string, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if err := l.failing(AskDeployKey); err != nil {
		return "", err
	}
	k, ok := l.deployKeys[[2]string{project, repokey.Normalise(repository)}]
	if !ok {
		return "", orgs.ErrNoCredentials
	}
	return k, nil
}

// RelinkHookSecret is the hook secret of the credentials named: a relink's, or the
// ones the link serves with; orgs.ErrNoCredentials for any other.
func (l *Links) RelinkHookSecret(ctx context.Context, project, repository, credentials string) (*authv1.LinkHookSecret, error) {
	if l.serving(project, repository, credentials) {
		return l.HookSecret(ctx, project, repository)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hooksAsked = append(l.hooksAsked, Ask{Project: project, Repository: repository})
	if err := l.failing(AskHookSecret); err != nil {
		return nil, err
	}
	r, ok := l.relinks[[2]string{project, repokey.Normalise(repository)}]
	if !ok || r.credentials != credentials {
		return nil, orgs.ErrNoCredentials
	}
	return &authv1.LinkHookSecret{Secret: r.hookSecret}, nil
}

// RelinkDeployKey is the deploy key of the credentials named: a relink's, or the
// ones the link serves with; orgs.ErrNoCredentials for any other.
func (l *Links) RelinkDeployKey(ctx context.Context, project, repository, credentials string) (string, error) {
	if l.serving(project, repository, credentials) {
		return l.DeployKey(ctx, project, repository)
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	if err := l.failing(AskDeployKey); err != nil {
		return "", err
	}
	r, ok := l.relinks[[2]string{project, repokey.Normalise(repository)}]
	if !ok || r.credentials != credentials {
		return "", orgs.ErrNoCredentials
	}
	return r.deployKey, nil
}

// serving is whether credentials are the ones the link serves with.
func (l *Links) serving(project, repository, credentials string) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	i := l.index([2]string{project, repokey.Normalise(repository)})
	return i >= 0 && credentials != "" && l.all[i].GetCredentials() == credentials
}
