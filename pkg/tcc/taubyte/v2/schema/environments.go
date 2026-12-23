package schema

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

// Environment is one deployment of a project, as the project declares it.
type Environment struct {
	// Name is the key it was written under.
	Name string
	// Branches feeding it, as globs. One branch may feed several deployments.
	Branches []string
	// Tags feeding it, as regular expressions a whole tag matches. With Branches as
	// well, only a tag whose commit is on one of them.
	Tags []string
	// Regions its state is kept in, empty when the cloud decides. Never set on a
	// shadow: the state is not a shadow's to place.
	Regions []string
	// Shadows is what this environment carries: deployments of their own, over its
	// state and its triggers.
	Shadows []Environment
	// Of is the environment a shadow shadows, and "" for one that stands alone. Not
	// authored — it is where the shadow was written.
	Of string
}

// EnvironmentsOf reads the environment table out of a project's own document
// without compiling it: a compile needs the declared names before it can tell an
// override from a typo. One document, no schema walk.
func EnvironmentsOf(fs fsys.FS, path string) ([]Environment, error) {
	s, err := yaseer.New(yaseer.VirtualFS(fs, path))
	if err != nil {
		return nil, err
	}
	// The PROJECT's own document, which is what Leaf("project") names — not
	// LayoutOf().Leaf, which is the document a SCOPE keeps its fields in.
	envs, err := environmentsIn(s.Query().Get(engine.LeafOf(CompileRoot())).Get(environmentsKey), "")
	if err != nil {
		return nil, err
	}
	return envs, fed(envs)
}

// fed refuses a deployment nothing can feed: one with no branch and no tag, or a tag
// format that is not a regular expression, would never deploy, and a push that
// reaches no environment is not a failure. It is read before any compile, by the
// plan of a push.
func fed(envs []Environment) error {
	var errs []error
	for _, d := range every(envs) {
		if len(d.Branches) == 0 && len(d.Tags) == 0 {
			errs = append(errs, fmt.Errorf("environment %s is fed by no branch and no tag", d.Name))
		}
		if err := tagFormats(d.Tags); err != nil {
			errs = append(errs, fmt.Errorf("environment %s: %w", d.Name, err))
		}
	}
	return errors.Join(errs...)
}

const (
	environmentsKey = "environments"
	shadowsKey      = "shadows"
	branchesKey     = "branches"
	tagsKey         = "tags"
	regionsKey      = "regions"
)

func environmentsIn(q *yaseer.Query, of string) ([]Environment, error) {
	names, err := q.List()
	if err != nil {
		return nil, nil // the compile refuses a project with no table; this read only reports it
	}
	out := make([]Environment, 0, len(names))
	for _, name := range names {
		at := q.Get(name)
		env := Environment{Name: name, Of: of}
		at.Get(branchesKey).Value(&env.Branches)
		at.Get(tagsKey).Value(&env.Tags)
		if of == "" {
			at.Get(regionsKey).Value(&env.Regions)
			env.Shadows, _ = environmentsIn(at.Get(shadowsKey), name)
		}
		out = append(out, env)
	}

	// Sorted: yaseer's List ranges a map, and an unstable deployment order cannot be
	// diffed.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// EnvironmentNames is every deployment a project declares, shadows included — the
// closed set of suffixes a document may carry.
func EnvironmentNames(envs []Environment) []string {
	var out []string
	for _, e := range envs {
		out = append(out, e.Name)
		for _, s := range e.Shadows {
			out = append(out, s.Name)
		}
	}
	return out
}

// EnvironmentsIn reads the table out of a compiled object, with or without its
// `object` wrapper, so a consumer holding what manifests published can resolve
// a branch without git.
func EnvironmentsIn(object map[string]any) []Environment {
	root := object
	if inner, ok := object[interp.ObjectKey].(map[string]any); ok {
		root = inner
	}

	table, ok := root[environmentsKey].(map[string]any)
	if !ok {
		return nil
	}
	return environmentsFrom(table, "")
}

// environmentsFrom is environmentsIn over a decoded map; the tests hold the two
// readers to the same shape and order.
func environmentsFrom(table map[string]any, of string) []Environment {
	out := make([]Environment, 0, len(table))
	for name, raw := range table {
		at, ok := raw.(map[string]any)
		if !ok {
			continue
		}

		env := Environment{Name: name, Of: of}
		env.Branches = stringsIn(at[branchesKey])
		env.Tags = stringsIn(at[tagsKey])
		if of == "" {
			env.Regions = stringsIn(at[regionsKey])
			if shadows, ok := at[shadowsKey].(map[string]any); ok {
				env.Shadows = environmentsFrom(shadows, name)
			}
		}
		out = append(out, env)
	}

	// Sorted for the reason environmentsIn is: the source is a map either way.
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// stringsIn reads a string list in either shape a compiled object arrives in:
// []string from an in-process compile, []any after manifests' JSON.
func stringsIn(v any) []string {
	switch list := v.(type) {
	case []string:
		return append([]string(nil), list...)
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// Push is what a push moved, as the environment table reads it: a branch, or a tag
// with the branches whose history holds its commit.
type Push struct {
	Branch string
	Tag    string
	// On is the branches holding a tag's commit, of those TagBranches names.
	On []string
}

const (
	branchRef = "refs/heads/"
	tagRef    = "refs/tags/"
)

// PushOf is the push of ref, a branch's or a tag's, and false for any other ref.
func PushOf(ref string) (Push, bool) {
	if branch, ok := strings.CutPrefix(ref, branchRef); ok && branch != "" {
		return Push{Branch: branch}, true
	}
	if tag, ok := strings.CutPrefix(ref, tagRef); ok && tag != "" {
		return Push{Tag: tag}, true
	}
	return Push{}, false
}

// Name is the branch or the tag pushed.
func (p Push) Name() string {
	if p.Tag != "" {
		return p.Tag
	}
	return p.Branch
}

// feeds is whether p deploys e: a branch of its own when it takes no tags, a tag in
// its formats when it takes no branches, and a tag in its formats on one of its
// branches when it takes both.
func (e Environment) feeds(p Push) bool {
	if p.Tag == "" {
		return len(e.Tags) == 0 && matchesAny(e.Branches, p.Branch)
	}
	if !matchesTag(e.Tags, p.Tag) {
		return false
	}
	if len(e.Branches) == 0 {
		return true
	}
	for _, branch := range p.On {
		if matchesAny(e.Branches, branch) {
			return true
		}
	}
	return false
}

// every is each environment followed by its shadows.
func every(envs []Environment) []Environment {
	var out []Environment
	for _, e := range envs {
		out = append(out, e)
		out = append(out, e.Shadows...)
	}
	return out
}

// Deployments is every deployment a push feeds, shadows included, in declaration
// order. A project with no table returns nothing rather than an invented name.
func Deployments(envs []Environment, p Push) []Environment {
	var out []Environment
	for _, e := range every(envs) {
		if e.feeds(p) {
			out = append(out, e)
		}
	}
	return out
}

// DeploymentNames is Deployments reduced to what a publish addresses.
func DeploymentNames(envs []Environment, p Push) []string {
	var out []string
	for _, e := range Deployments(envs, p) {
		out = append(out, e.Name)
	}
	return out
}

// TagBranches is the branch globs a pushed tag must be on, for the deployments that
// take it and branches as well: what a caller holding the repository checks the tag's
// commit against to fill On. Nothing for a branch, or when no such deployment takes
// the tag.
func TagBranches(envs []Environment, p Push) []string {
	if p.Tag == "" {
		return nil
	}
	var out []string
	for _, e := range every(envs) {
		if len(e.Branches) > 0 && matchesTag(e.Tags, p.Tag) {
			out = append(out, e.Branches...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func matchesTag(formats []string, tag string) bool {
	for _, f := range formats {
		if MatchTag(f, tag) {
			return true
		}
	}
	return false
}

// MatchTag is whether tag is in format, a regular expression the whole tag matches.
// A format that is not one matches nothing, and the schema refuses it where it is
// written.
func MatchTag(format, tag string) bool {
	re, err := tagPattern(format)
	return err == nil && re.MatchString(tag)
}

func tagPattern(format string) (*regexp.Regexp, error) {
	if format == "" {
		return nil, errors.New("a tag format is empty")
	}
	return regexp.Compile("^(?:" + format + ")$")
}

// tagFormats refuses a tag format that is not a regular expression.
func tagFormats(formats []string) error {
	var errs []error
	for _, f := range formats {
		if _, err := tagPattern(f); err != nil {
			errs = append(errs, fmt.Errorf("tag format %q: %w", f, err))
		}
	}
	return errors.Join(errs...)
}

func matchesAny(globs []string, branch string) bool {
	for _, g := range globs {
		if MatchBranch(g, branch) {
			return true
		}
	}
	return false
}

// MatchBranch is the glob a `branches` entry is. `*` crosses `/` (unlike
// path.Match), so `["*"]` matches `feature/checkout`; `?` is one character.
// git-check-ref-format forbids `*` and `?` in branch names, so nothing needs
// escaping.
func MatchBranch(glob, branch string) bool {
	if glob == "" {
		return false
	}
	var pattern strings.Builder
	pattern.WriteString("^")
	for _, r := range glob {
		switch r {
		case '*':
			pattern.WriteString(".*")
		case '?':
			pattern.WriteString(".")
		default:
			pattern.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	pattern.WriteString("$")

	re, err := regexp.Compile(pattern.String())
	if err != nil {
		return false
	}
	return re.MatchString(branch)
}

// WithProjectEnvironments reads the table off the project at `fs`/`path` and declares
// it, so a caller says where the project is once instead of listing its environments.
func WithProjectEnvironments(fs fsys.FS, path string) Option {
	return func(c *interp.Compiler) error {
		envs, err := EnvironmentsOf(fs, path)
		if err != nil {
			return err
		}
		return interp.WithVariable(EnvironmentVar, EnvironmentNames(envs)...)(c)
	}
}
