package schema

import (
	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"github.com/taubyte/tau/pkg/tcc/session"
)

// Session is the editable configuration session (pkg/tcc/session), re-exported so a Go
// caller — tau-cli, the console's server side — depends only on this package.
type (
	Session        = session.Session
	CompileOptions = session.CompileOptions
	Kind           = session.Kind
	FieldIssue     = session.FieldIssue
)

var bindings = bindingsIn(nil)

// bindingsIn wires the generic session to this vocabulary: what its schema root answers
// by itself, its compile, and the views r cuts; nil is WithNoRegions' answer, which is
// one view of everything.
func bindingsIn(r Regions) session.Bindings {
	b := session.FromSchema(CompileRoot())
	b.CompilerFor = v2CompilerFor
	b.Viewer = v2Viewer{regions: r}
	return b
}

// v2Viewer is Views, as the session asks for it.
type v2Viewer struct{ regions Regions }

func (v v2Viewer) Views(flat map[string]any, environment string) ([]session.View, []session.Note, error) {
	views, findings, err := Views(flat, WithRegions(v.regions), AuditIn(environment))
	notes := make([]session.Note, 0, len(findings))
	for _, f := range findings {
		notes = append(notes, session.Note{Severity: string(f.Severity), Kind: f.Kind, Name: f.Name,
			Scope: f.Scope, ID: f.ID, Title: f.Title, Detail: f.Detail})
	}
	if err != nil {
		return nil, notes, err
	}
	out := make([]session.View, 0, len(views))
	for _, view := range views {
		roles := make(map[string]string, len(view.Roles))
		for id, role := range view.Roles {
			roles[id] = string(role)
		}
		out = append(out, session.View{Destination: view.Region, Object: view.Object, Roles: roles})
	}
	return out, notes, nil
}

// NewSession opens an editable session over the config under dir in fs, bound to
// this vocabulary.
func NewSession(fs fsys.FS, dir string) (*Session, error) { return session.New(fs, dir, bindings) }

// NewSessionIn is NewSession whose views are cut by the Regions given — what a build
// serving those regions would publish.
func NewSessionIn(fs fsys.FS, dir string, r Regions) (*Session, error) {
	return session.New(fs, dir, bindingsIn(r))
}

// AdoptSession opens a session directly over fs (no copy), for a caller that already
// owns a private filesystem.
func AdoptSession(fs fsys.FS) (*Session, error) { return session.Adopt(fs, bindings) }

// Locate is Session.Locate for a compile no session ran: where a document is follows
// from its address alone.
func Locate(err error) error {
	s, e := AdoptSession(fsys.NewMem())
	if e != nil {
		return err
	}
	return s.Locate(err)
}

func v2CompilerFor(fs fsys.FS, o session.CompileOptions) (*interp.Compiler, error) {
	opts := []Option{WithVirtual(fs, "/")}
	if o.Branch != "" {
		opts = append(opts, WithBranch(o.Branch))
	}
	if o.Project != "" {
		opts = append(opts, WithProject(o.Project))
	}
	// THE WHOLE TABLE IS DECLARED, the way deploy compiles: one document carries every
	// deployment's spelling, so a suffix is a field and not a typo, bound or not.
	declared, err := EnvironmentsOf(fs, "/")
	if err != nil {
		return nil, err
	}
	if len(declared) > 0 {
		opts = append(opts, WithEnvironments(EnvironmentNames(declared)...))
	}
	if o.Environment != "" {
		opts = append(opts, WithEnvironment(o.Environment))
	}
	return New(opts...)
}
