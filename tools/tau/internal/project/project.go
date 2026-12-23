// Package project is a v2 project directory as the CLI edits it, through the
// schema's editable session (pkg/tcc/session via pkg/tcc/taubyte/v2/schema).
//
// EVERYTHING ABOUT THE VOCABULARY COMES FROM THE SESSION: which kinds exist, a
// resource's address and file, its id, which fields it still owes. Nothing here
// names a kind or a field; the one piece of content that does is the starter
// project, which is a document an author would write, compiled by its test.
package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	"github.com/taubyte/tau/pkg/tcc/session"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/tools/tau/internal/config"
)

type Project struct {
	dir     string
	s       *schema.Session
	touched map[string][]string
}

// Open stages the configuration documents under dir — its yaml, and nothing in
// a dot-directory (.git, .tau) — into a private session.
func Open(dir string) (*Project, error) {
	mem := fsys.NewMem()
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".yaml" {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return mem.WriteFile("/"+filepath.ToSlash(rel), data, 0o644)
	})
	if err != nil {
		return nil, err
	}
	s, err := schema.AdoptSession(mem)
	if err != nil {
		return nil, err
	}
	return &Project{dir: dir, s: s, touched: map[string][]string{}}, nil
}

// IsProject reports whether dir holds a project root document.
func (p *Project) IsProject() bool { return p.s.Exists(p.s.Root()) }

// Kinds are the resource kinds the vocabulary declares, sorted by name.
func Kinds() []session.Kind {
	p, err := schema.AdoptSession(fsys.NewMem())
	if err != nil {
		return nil
	}
	kinds := p.Kinds()
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].Name < kinds[j].Name })
	return kinds
}

// identity is what the vocabulary calls a resource's id and name fields.
func identity() (id, name string) { return engine.IdentityOf(schema.CompileRoot()) }

// Name is the project's name, read from its root document.
func (p *Project) Name() string {
	_, nameField := identity()
	v, err := p.s.Get(p.s.Root(), []string{nameField})
	if err != nil {
		return ""
	}
	name, _ := v.(string)
	return name
}

// ID is the id the cloud issued the project, which `tau link` wrote beside it, or
// UnissuedProject for a project no cloud has issued one yet.
func (p *Project) ID() string {
	l, err := config.ReadLink(p.dir)
	if err != nil {
		return schema.UnissuedProject
	}
	return l.ProjectID
}

// IDOf is the id of the kind at address, its name or scope/name for one in a scope,
// read from the configuration, or an error naming what it does not declare.
func (p *Project) IDOf(kind, address string) (string, error) {
	scope, name := "", address
	if i := strings.LastIndex(address, "/"); i >= 0 {
		scope, name = address[:i], address[i+1:]
	}
	res, err := p.s.Address(kind, name, scope)
	if err != nil {
		return "", err
	}
	if !p.s.Exists(res) {
		return "", fmt.Errorf("the project declares no %s %q; declare it first (tau new %s %s)", kind, address, kind, name)
	}
	idField, _ := identity()
	v, err := p.s.Get(res, []string{idField})
	if err != nil {
		return "", err
	}
	id, _ := v.(string)
	if id == "" {
		return "", fmt.Errorf("%s %q has no id", kind, address)
	}
	return id, nil
}

// AddressesByID is every instance of kind the configuration declares, in every scope,
// by id: its address as IDOf reads one.
func (p *Project) AddressesByID(kind string) map[string]string {
	out := map[string]string{}
	res, err := p.s.Address(kind, "_", "")
	if err != nil {
		return out
	}
	group := res[0]
	var container string
	for _, k := range p.s.Kinds() {
		if k.Container {
			container = k.Group
		}
	}
	idField, _ := identity()

	var walk func(at []string, scope string)
	walk = func(at []string, scope string) {
		names, _ := p.s.List(append(slices.Clone(at), group))
		for _, name := range names {
			v, _ := p.s.Get(append(slices.Clone(at), group, name), []string{idField})
			if id, _ := v.(string); id != "" {
				out[id] = path.Join(scope, name)
			}
		}
		if container == "" {
			return
		}
		scopes, _ := p.s.List(append(slices.Clone(at), container))
		for _, sc := range scopes {
			walk(append(slices.Clone(at), container, sc), path.Join(scope, sc))
		}
	}
	walk(nil, "")
	return out
}

// Issue is a field a resource still owes, or holds wrongly.
type Issue = session.FieldIssue

// New adds a resource of kind named name, inside scope ("" for the project
// root; a/b for nested scopes), with the field values given — each a path of
// segments joined by "." and a yaml value. Its id is minted by the vocabulary's
// generator. It returns the resource's address and what it still owes.
func (p *Project) New(kind, name, scope string, values map[string]string) ([]string, []Issue, error) {
	res, err := p.s.Address(kind, name, scope)
	if err != nil {
		return nil, nil, err
	}
	if p.s.Exists(res) {
		return nil, nil, fmt.Errorf("%s already exists", strings.Join(res, "/"))
	}
	idField, _ := identity()
	id, err := p.s.Generate(res, []string{idField})
	if err != nil {
		return nil, nil, err
	}
	if err := p.s.Set(res, []string{idField}, id); err != nil {
		return nil, nil, err
	}
	p.touch(res)
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := p.SetField(res, k, values[k]); err != nil {
			return nil, nil, err
		}
	}
	return res, p.s.ValidateResource(res), nil
}

// SetField sets one field of res from its text form: the field is dotted
// segments, the value is read as yaml so lists, numbers and booleans arrive
// typed. The value is checked against the field's declared rule first.
func (p *Project) SetField(res []string, field, text string) error {
	path := strings.Split(field, ".")
	value, err := parseValue(text)
	if err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if err := p.s.ValidateField(res, path, value); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if err := p.s.Set(res, path, value); err != nil {
		return err
	}
	p.touch(res)
	return nil
}

// CheckField reports whether text is a value field of res accepts, without
// setting it — what a prompt asks between keystrokes.
func (p *Project) CheckField(res []string, field, text string) error {
	value, err := parseValue(text)
	if err != nil {
		return err
	}
	return p.s.ValidateField(res, strings.Split(field, "."), value)
}

func (p *Project) Issues(res []string) []Issue { return p.s.ValidateResource(res) }

func parseValue(text string) (any, error) {
	var v any
	if err := yaml.Unmarshal([]byte(text), &v); err != nil {
		return nil, err
	}
	if v == nil {
		return text, nil
	}
	return v, nil
}

func (p *Project) touch(res []string) { p.touched[strings.Join(res, "/")] = res }

// Save writes every document this session changed back into the directory,
// and nothing else — a document the CLI did not touch is not rewritten.
// It returns the paths written, relative to the directory.
func (p *Project) Save() ([]string, error) {
	var written []string
	keys := make([]string, 0, len(p.touched))
	for k := range p.touched {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rel, data, err := p.s.Serialize(p.touched[k])
		if err != nil {
			return written, err
		}
		dst := filepath.Join(p.dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return written, err
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return written, err
		}
		written = append(written, rel)
	}
	p.touched = map[string][]string{}
	return written, nil
}

// Report is what validating a project found.
type Report struct {
	// Error is the compile failure, when the project does not compile.
	Error string `json:"error,omitempty"`
	// Findings are the cross-resource audit's: Broken, Check, Note.
	Findings []session.Note `json:"findings"`
	// Deferred are checks the compiler cannot answer itself (a DNS name, an
	// image) and leaves to whoever deploys.
	Deferred []interp.NextValidation `json:"deferred,omitempty"`
}

// Broken reports whether the project cannot deploy as written.
func (r Report) Broken() bool {
	if r.Error != "" {
		return true
	}
	for _, f := range r.Findings {
		if f.Severity == string(schema.Broken) {
			return true
		}
	}
	return false
}

// Validate compiles the project for environment ("" for the bare keys) and
// audits it as a build judges it before a cloud does: the cut is previewed across
// the regions the project itself names (schema.Preview), so whether a cloud serves
// those regions is left to the cloud, and everything else a cloud would refuse is
// refused here.
func (p *Project) Validate(ctx context.Context, environment string) Report {
	opts := schema.CompileOptions{Environment: environment, RootID: p.ID()}
	deferred, err := p.s.Validate(ctx, opts)
	if err != nil {
		return Report{Error: err.Error(), Findings: []session.Note{}}
	}
	regions := schema.WithNoRegions()
	if obj, _, err := p.s.Compile(ctx, opts); err == nil {
		if named := schema.RegionsNamed(obj.Flat()); len(named) > 0 {
			regions = schema.Preview(named...)
		}
	}
	s, err := schema.NewSessionIn(p.s.FS(), "/", regions)
	if err != nil {
		return Report{Error: err.Error(), Findings: []session.Note{}}
	}
	viewed, err := s.Views(ctx, opts)
	r := Report{Findings: append([]session.Note{}, viewed.Notes...), Deferred: deferred}
	if err != nil && !errors.Is(err, schema.ErrUnviewable) {
		r.Error = err.Error()
	}
	return r
}

// Views cuts the compiled project into the views its destinations hold.
func (p *Project) Views(ctx context.Context, environment string) (session.Viewed, error) {
	return p.s.Views(ctx, schema.CompileOptions{Environment: environment, RootID: p.ID()})
}

// Environments are the deployments the project declares.
func (p *Project) Environments() []string { return schema.EnvironmentNames(p.declared()) }

// Declared is the environment table, refused as a cloud's plan of a push refuses it.
func (p *Project) Declared() ([]schema.Environment, error) {
	return schema.EnvironmentsOf(p.s.FS(), "/")
}

func (p *Project) declared() []schema.Environment {
	envs, err := p.Declared()
	if err != nil {
		return nil
	}
	return envs
}

// Deployments are the environments a push to branch feeds.
func (p *Project) Deployments(branch string) []string {
	return schema.DeploymentNames(p.declared(), schema.Push{Branch: branch})
}

// Compiled is the project compiled for one deployment from branch — the
// options a cloud's deploy compiles with, so the bytes are what it would
// publish.
func (p *Project) Compiled(ctx context.Context, branch, environment string) ([]byte, error) {
	obj, _, err := p.s.Compile(ctx, schema.CompileOptions{Branch: branch, Environment: environment, RootID: p.ID()})
	if err != nil {
		return nil, err
	}
	msg, err := specs.Map(obj)
	if err != nil {
		return nil, err
	}
	return specs.Encode(msg)
}
