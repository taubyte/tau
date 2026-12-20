// Package session is an editable configuration session over a yaseer document
// tree: fields and resources by path, compile or validate, and copy-on-write
// forks merged back. The browser wasm exposes the same abstraction. The core is
// DSL-agnostic; compilation is injected via CompilerFor.
package session

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/interp"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
	"gopkg.in/yaml.v3"
)

// CompilerFor builds a compiler over a filesystem for the given compile
// parameters. The schema package supplies the binding; the session never
// imports schema, keeping the dependency one-way.
type CompilerFor func(fs fsys.FS, opts CompileOptions) (*interp.Compiler, error)

// FieldValidator runs a DSL's declared single-value field validators (enum, string
// shape, cid, ...) for partial validation — no compile. Injected by the
// binding, since the session core is DSL-agnostic.
type FieldValidator interface {
	// ValidateField runs one field's validator; nil if the field has none.
	ValidateField(group string, field []string, value any) error
	// Fields returns the authored paths of a resource group's validated fields.
	Fields(group string) [][]string
	// RequiredFields returns a resource group's required fields — asked for
	// separately because a missing field has no value for the value-driven
	// checks to run against.
	RequiredFields(group string) []RequiredField
}

// FieldRef is where a field may be authored.
type FieldRef struct {
	Path []string
	// AnyOf is every location the field may be authored at when the DSL gives more
	// than one (object/size or streaming/size); AnyOf[0] == Path.
	AnyOf [][]string
}

// RequiredField is a field whose absence is an error. When is nil when always
// required; otherwise it names the sibling to read, and WhenIn the values that
// require it.
type RequiredField struct {
	FieldRef
	When   *FieldRef
	WhenIn []string

	// WhenBranch: the discriminator's value is the key written under WhenBranchAt
	// (`build: {commands: {...}}`); When is nil then. WhenBranchAt may be empty, the
	// branch sitting at the resource's root.
	WhenBranch   bool
	WhenBranchAt []string

	// Opened: a switch required only once the block its branches go in is written.
	// Switch is the switch's name.
	Opened []string
	Switch string

	// In is where the field's entries are, when it is a field of each entry of a group
	// or each element of a list; Path is then relative to one entry. List says the
	// entries are positions rather than names.
	In   []string
	List bool

	// Claimed is every key under In that is the holder's own field rather than an
	// entry.
	Claimed []string
}

// Completer supplies a DSL's field completion sources: the fixed candidates (enum
// members) and, for a reference field, what it names and where that is looked for.
// Injected by the binding.
type Completer interface {
	// Field returns what a field may hold. found is false when the field is unknown
	// (no such attribute path).
	Field(group string, field []string) (values FieldValues, found bool)
}

// FieldValues is what a field may hold: fixed candidates, and for a reference what it
// names.
type FieldValues struct {
	Values []string
	Ref    *Reference
	// Key says the field is a group, and what it may hold is a new entry's key: a
	// reference's name in the resource's own scope, never a path.
	Key bool
}

// Reference is what a reference field names. Paths are authored, from the resource.
type Reference struct {
	// Group is the kind named; empty when KindFrom's value says it.
	Group    string
	KindFrom []string
	// NameFrom is, for a group's entries filed under their target's name, the field of
	// an entry that names the target instead.
	NameFrom string
}

// Layout maps a resource address to its document. nil means every address is a
// leaf document.
type Layout interface {
	// ContainerDoc returns the document name (e.g. "config") a container group's
	// instances keep their own fields in; "" if group is not a container.
	ContainerDoc(group string) string
	// RootDoc is the root document's name (e.g. "config").
	RootDoc() string
	// Kinds lists the DSL's resource kinds — its top-level groups.
	Kinds() []Kind
}

// IdentifiedLayout is a Layout that also says what a resource's id and name are called.
// Optional, because a DSL of plain documents has neither; a session over one simply
// cannot look a resource up by name.
type IdentifiedLayout interface {
	Layout
	Identity() (id, name string)
}

// Kind is one kind the DSL names: Group is its directory key, Name the declared
// singular, accepted as an alias. Container kinds hold resources of their own
// and are not compiled resources; editing is uniform, so branch on Container,
// never on a kind's name.
type Kind struct {
	Name      string `json:"name"`
	Group     string `json:"group"`
	Container bool   `json:"container"`
}

// Generator mints values for the DSL's generated fields (a resource id), so
// every consumer stops carrying its own "how do I make an id".
type Generator interface {
	// GeneratedBy returns the generator id declared for a field, or "" if the
	// field is authored rather than generated.
	GeneratedBy(group string, field []string) string
	// Generate mints a value for that generator, mixing in seed for uniqueness.
	Generate(kind string, seed ...any) (string, error)
}

// Bindings wires a Session to a specific DSL: how to compile it (required), how
// to partial-validate its fields, how to complete field values, how its
// documents are laid out, and how its generated fields are minted (all optional).
type Bindings struct {
	CompilerFor    CompilerFor
	FieldValidator FieldValidator
	Completer      Completer
	Layout         Layout
	Generator      Generator
	// Viewer cuts a compiled configuration into the views its destinations hold. Unset,
	// a session has one view, the whole configuration.
	Viewer Viewer
}

// CompileOptions are the per-compile parameters (empty Branch uses the compiler's
// default).
type CompileOptions struct {
	Branch string
	// RootID is the root's identity, when the DSL is given it rather than reading it
	// from a document: such a DSL refuses a compile without one.
	RootID string
	// Environment is the deployment compiled for, when the DSL compiles per
	// deployment; empty compiles the bare keys.
	Environment string
}

// Session is an editable configuration, resident on a private in-memory
// filesystem. Not safe for concurrent use.
type Session struct {
	fs     fsys.FS
	seer   *yaseer.Seer
	bind   Bindings
	parent *Session // non-nil for a fork (see Fork/Merge)
}

// New stages the config under dir in src into a private in-memory copy and opens
// an editable session over it. bind wires the DSL (see the schema package's
// NewSession).
func New(src fsys.FS, dir string, bind Bindings) (*Session, error) {
	mem := fsys.NewMem()
	if err := copyTree(src, dir, mem, "/"); err != nil {
		return nil, err
	}
	return Adopt(mem, bind)
}

// Adopt opens a session directly over fs (no copy) — for callers that already own
// a private filesystem (e.g. a freshly decompiled config). The session then owns
// fs; don't mutate it behind the session's back.
func Adopt(fs fsys.FS, bind Bindings) (*Session, error) {
	sr, err := yaseer.New(yaseer.VirtualFS(fs, "/"))
	if err != nil {
		return nil, err
	}
	return &Session{fs: fs, seer: sr, bind: bind}, nil
}

// FS exposes the session's working filesystem (read-only intent; for compilers /
// inspection).
func (s *Session) FS() fsys.FS { return s.fs }

// docPath maps a resource address to the segments of its document, rejecting
// malformed addresses (which once created files beside the real directory). A
// container instance's address is its group form; its fields' document is
// layout. The leaf-suffixed form is a legacy alias.
func (s *Session) docPath(res []string) ([]string, error) {
	if len(res) == 0 {
		return nil, errors.New("session: empty resource address")
	}
	if slices.Contains(res, "") {
		return nil, fmt.Errorf("session: %q is not a resource address (an empty segment)", strings.Join(res, "/"))
	}
	l := s.bind.Layout
	if l == nil {
		return res, nil // no layout wired: every address is a leaf document
	}
	bad := func(why string) error {
		return fmt.Errorf("session: %q is not a resource address (%s)", strings.Join(res, "/"), why)
	}

	// Scopes nest, so addresses do too.
	rest := res
	for len(rest) >= 2 && l.ContainerDoc(rest[0]) != "" {
		rest = rest[2:]
	}

	switch len(rest) {
	case 0:
		// the address ended on a scope: its own fields live in the document the layout
		// names, which is layout rather than something a caller should have to spell
		return append(append([]string{}, res...), l.ContainerDoc(res[len(res)-2])), nil
	case 1:
		// [.., container, instance, containerDoc] — the legacy explicit form, and the
		// root document, which is the one address with no group above it
		if len(res) == len(rest) {
			if rest[0] != l.RootDoc() {
				return nil, bad("a resource needs a group and a name")
			}
			return res, nil
		}
		if doc := l.ContainerDoc(res[len(res)-3]); doc == "" || rest[0] != doc {
			return nil, bad("only a container instance's document is addressable three deep")
		}
	case 2:
		// [.., group, name] — a resource, at whatever depth its scopes put it
		if l.ContainerDoc(rest[0]) != "" {
			return nil, bad(strconv.Quote(rest[0]) + " is a scope, and a scope holds resources rather than being one at this depth")
		}
	default:
		return nil, bad("a resource is a kind and a name, inside as many scopes as it lives in")
	}
	return res, nil
}

func (s *Session) query(res, field []string) (*yaseer.Query, error) {
	doc, err := s.docPath(res)
	if err != nil {
		return nil, err
	}
	q := s.seer.Get(doc[0])
	for _, seg := range doc[1:] {
		q = q.Get(seg)
	}
	q = q.Document()
	for _, seg := range field {
		q = q.Get(seg)
	}
	return q, nil
}

// Get reads a field of a resource; a nil/absent value returns (nil, error).
func (s *Session) Get(res, field []string) (any, error) {
	q, err := s.query(res, field)
	if err != nil {
		return nil, err
	}
	var v any
	if err := q.Value(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// Set writes a field of a resource (raw write — no validation; see Validate).
func (s *Session) Set(res, field []string, value any) error {
	q, err := s.query(res, field)
	if err != nil {
		return err
	}
	return q.Set(value).Commit()
}

// Delete removes a whole resource (field == nil/empty) or a single field of it.
// Deleting a container instance removes its directory, and with it whatever
// resources it still held.
func (s *Session) Delete(res, field []string) error {
	if len(field) > 0 {
		q, err := s.query(res, field)
		if err != nil {
			return err
		}
		return q.Delete().Commit()
	}
	doc, err := s.docPath(res)
	if err != nil {
		return err
	}
	// Deletion addresses the resource ITSELF, not its document: a leaf resource
	// is its file, removed unread, and a container instance is its whole directory.
	if len(doc) == len(res) {
		folder, name, err := s.folderOf(res)
		if err != nil {
			return err
		}
		return folder.RemoveDocument(name).Commit()
	}
	q := s.seer.Get(res[0])
	for _, seg := range res[1:] {
		q = q.Get(seg)
	}
	return q.Delete().Commit()
}

// List returns the names under a folder path (resource names, scope names, ...).
func (s *Session) List(p []string) ([]string, error) {
	q := s.seer.Get(p[0])
	for _, seg := range p[1:] {
		q = q.Get(seg)
	}
	return q.List()
}

// Compile is the configuration as it runs, lowerings applied, so nobody can
// forget to lower.
func (s *Session) Compile(ctx context.Context, opts CompileOptions) (interp.Object, []interp.NextValidation, error) {
	c, err := s.compiler(opts)
	if err != nil {
		return nil, nil, err
	}
	obj, validations, err := c.Compile(ctx)
	return obj, validations, s.Locate(err)
}

// Locate says where a compile error is written when the compile could only say whose it
// was: a reference naming nothing comes back from the compile as its resource and field,
// and this finds the resource's document.
func (s *Session) Locate(err error) error {
	var ref *interp.ReferenceError
	if !errors.As(err, &ref) {
		return err
	}
	res, e := s.Address(ref.Kind, ref.Name, ref.Scope)
	if e != nil {
		return err
	}
	at, e := s.Location(res)
	if e != nil {
		return err
	}
	return &engine.LocatedError{File: "/" + at, Field: ref.Field, Err: err}
}

// Authored is the configuration as it was WRITTEN — no lowerings applied. It is what an
// editor shows, and what decompile round-trips: a generated resource must never be
// written back to somebody's repository.
func (s *Session) Authored(ctx context.Context, opts CompileOptions) (interp.Object, []interp.NextValidation, error) {
	c, err := s.compiler(opts)
	if err != nil {
		return nil, nil, err
	}
	obj, validations, err := c.Authored(ctx)
	return obj, validations, s.Locate(err)
}

// Validate compiles for diagnostics only, validating what runs: a lowering that
// produces a rejected document cannot be deployed.
func (s *Session) Validate(ctx context.Context, opts CompileOptions) ([]interp.NextValidation, error) {
	_, validations, err := s.Compile(ctx, opts)
	return validations, err
}

func (s *Session) compiler(opts CompileOptions) (*interp.Compiler, error) {
	if err := s.seer.Sync(); err != nil {
		return nil, err
	}
	return s.bind.CompilerFor(s.fs, opts)
}

// ValidateField checks one field against value without compiling: the DSL's
// single-value validator and, for a reference, that the name exists where the
// reference looks for it. nil when partial validation is not wired or the field has
// no constraint.
func (s *Session) ValidateField(res, field []string, value any) error {
	group := s.resGroup(res)
	if s.bind.FieldValidator != nil {
		if err := s.bind.FieldValidator.ValidateField(group, field, value); err != nil {
			return err
		}
	}
	if s.bind.Completer != nil {
		if fv, _ := s.bind.Completer.Field(group, field); fv.Ref != nil {
			if err := s.checkRef(res, *fv.Ref, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// validName refuses an address whose name the kind's name rule refuses.
func (s *Session) validName(res []string) error {
	_, field := s.identity()
	if field == "" || s.bind.FieldValidator == nil {
		return nil
	}
	group, name := s.resGroup(res), []string{field}
	if !slices.ContainsFunc(s.bind.FieldValidator.Fields(group), func(f []string) bool { return slices.Equal(f, name) }) {
		return nil
	}
	if err := s.bind.FieldValidator.ValidateField(group, name, res[len(res)-1]); err != nil {
		return fmt.Errorf("session: %q is not a name for it: %w", res[len(res)-1], err)
	}
	return nil
}

// checkRef verifies that every path in value names a resource from res, in the one
// scope the path says (engine.RefPath). A reference whose kind is not chosen yet, or
// names no kind of this DSL, has nothing to be checked against.
func (s *Session) checkRef(res []string, ref Reference, value any) error {
	k, ok := s.refKind(res, ref)
	if !ok {
		return nil
	}
	own := s.ownScope(res)
	for _, written := range asStrings(value) {
		if written == "" {
			continue
		}
		scope, name := engine.RefPath(own, written)
		if !slices.Contains(s.namesIn(scope, k.Group), name) {
			return fmt.Errorf("no %s named %q in scope", k.Name, written)
		}
	}
	return nil
}

func asStrings(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// FieldIssue is one failed check, attributed to the field that failed it. Field
// is the authored path ("block/items" as ["block","items"]); empty means
// the issue is about the resource as a whole.
type FieldIssue struct {
	Field   []string `json:"field"`
	Message string   `json:"message"`
	// Where the field is written, or, for one that is missing, the nearest value on its
	// path the document holds; for a document that does not parse, where it breaks.
	File   string `json:"file,omitempty"`
	Line   int    `json:"line,omitempty"`
	Column int    `json:"column,omitempty"`
}

// ValidateResource checks every constrained field of one resource, compile-free,
// returning each failure attributed to its declared field; deferred external
// checks stay in Validate.
func (s *Session) ValidateResource(res []string) []FieldIssue {
	if s.bind.FieldValidator == nil {
		return nil
	}
	// Placed in the text as written, which an edit not yet written has no place in.
	if err := s.seer.Sync(); err != nil {
		return []FieldIssue{{Field: []string{}, Message: err.Error()}}
	}
	if q, err := s.query(res, nil); err == nil {
		var bad *yaseer.YAMLError
		if errors.As(q.Unreadable(), &bad) {
			return []FieldIssue{{Field: []string{}, Message: bad.Err.Error(), File: bad.FilePath, Line: bad.Line, Column: bad.Column}}
		}
	}
	group := s.resGroup(res)
	var issues []FieldIssue
	// A required field that is absent has no value to check, so it is looked for by
	// name.
	for _, required := range s.bind.FieldValidator.RequiredFields(group) {
		for _, rf := range s.atEachEntry(res, required) {
			if !s.requiredNow(res, rf) || s.hasValue(res, rf.FieldRef) {
				continue
			}
			at, opened := s.authoredAt(res, rf.FieldRef)
			msg := fmt.Sprintf("required field %q is missing", strings.Join(at, "/"))
			switch {
			case rf.Opened != nil:
				at, msg = rf.Opened, fmt.Sprintf("attribute %s has an empty key: write %s", rf.Switch, oneOf(rf.locations()))
			case rf.When != nil && len(rf.WhenIn) == 0:
				msg = fmt.Sprintf("%s is required when %s is set", strings.Join(at, "/"), strings.Join(rf.When.Path, "/"))
			case rf.When != nil:
				msg = fmt.Sprintf("%s is required when %s is %s", strings.Join(at, "/"),
					strings.Join(rf.When.Path, "/"), strings.Join(rf.WhenIn, " or "))
			case len(rf.AnyOf) > 1 && !opened:
				msg = "one of " + alternatives(rf.AnyOf) + " is required"
			}
			issues = append(issues, s.placed(res, FieldIssue{Field: at, Message: msg}))
		}
	}
	for _, f := range s.bind.FieldValidator.Fields(group) {
		v, err := s.Get(res, f)
		if err != nil {
			continue // absent -> already reported above if required
		}
		if e := s.ValidateField(res, f, v); e != nil {
			issues = append(issues, s.placed(res, FieldIssue{Field: f, Message: e.Error()}))
		}
	}
	return issues
}

// oneMapping refuses text that parses as anything but one YAML mapping.
func oneMapping(text []byte) error {
	dec := yaml.NewDecoder(bytes.NewReader(text))
	var node yaml.Node
	if err := dec.Decode(&node); err != nil || node.Kind == 0 {
		return nil
	}
	var doc any
	if err := node.Decode(&doc); err != nil {
		return nil
	}
	if _, isMap := doc.(map[string]any); doc != nil && !isMap {
		return errors.New("session: a resource's document is a mapping")
	}
	var more any
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return errors.New("session: a resource's document is one YAML document")
	}
	return nil
}

// placed is issue at where its field is written, or, for a field that is missing, at
// the nearest value on its path the document holds.
func (s *Session) placed(res []string, issue FieldIssue) FieldIssue {
	q, err := s.query(res, issue.Field)
	if err != nil {
		return issue
	}
	q.Resolves()
	issue.File, issue.Line, issue.Column = q.Location()
	return issue
}

// FieldAt is the field written at a line and column of a resource's document,
// counting both from one: a key, its value or a line indented under the key is that
// key's, and a line indented no deeper than a key is the mapping holding it, where a
// new key would go. It is empty for the resource's own top level. A document that does
// not parse answers from the lines before its break, so a key being typed is placed.
func (s *Session) FieldAt(res []string, line, column int) ([]string, error) {
	if err := s.seer.Sync(); err != nil {
		return nil, err
	}
	q, err := s.query(res, nil)
	if err != nil {
		return nil, err
	}
	at := q.At(line, column)
	if at == nil {
		return nil, fmt.Errorf("%s has no document", strings.Join(res, "/"))
	}
	return at, nil
}

// atEachEntry is a required field once for the resource, or, for a field of a group's
// entries or a list's elements, once per entry the document has, addressed from the
// resource. An entry that is not there owes nothing.
func (s *Session) atEachEntry(res []string, rf RequiredField) []RequiredField {
	if len(rf.In) == 0 {
		return []RequiredField{rf}
	}
	v, err := s.Get(res, rf.In)
	if err != nil {
		return nil
	}
	var entries []string
	switch held := v.(type) {
	case []any:
		for i := range held {
			entries = append(entries, strconv.Itoa(i))
		}
	case map[string]any:
		for name := range held {
			if !slices.Contains(rf.Claimed, name) {
				entries = append(entries, name)
			}
		}
		sort.Strings(entries)
	}
	out := make([]RequiredField, 0, len(entries))
	for _, entry := range entries {
		at := append(append([]string{}, rf.In...), entry)
		under := func(p []string) []string { return append(append([]string{}, at...), p...) }
		one := rf
		one.In = nil
		one.Path = under(rf.Path)
		one.AnyOf = nil
		for _, p := range rf.AnyOf {
			one.AnyOf = append(one.AnyOf, under(p))
		}
		if rf.When != nil {
			one.When = &FieldRef{Path: under(rf.When.Path)}
		}
		if rf.WhenBranch {
			one.WhenBranchAt = under(rf.WhenBranchAt)
		}
		if rf.Opened != nil {
			one.Opened = under(rf.Opened)
		}
		out = append(out, one)
	}
	return out
}

// hasValue reports whether a field is authored at any of its locations.
func (s *Session) hasValue(res []string, f FieldRef) bool {
	// Candidates: every location the DSL allows. Built
	// with an explicit loop rather than appending to AnyOf — that slice comes
	// from the binding and appending to it can write into its backing array.
	for _, p := range f.locations() {
		if len(p) == 0 {
			continue
		}
		// Present but empty is not present: an empty list says
		// nothing. Matches what the compiler rejects at load.
		if v, err := s.Get(res, p); err == nil && !isBlank(v) {
			return true
		}
	}
	return false
}

// locations is every place a field may be authored: its candidate paths (one,
// unless the DSL branches).
func (f FieldRef) locations() [][]string {
	if len(f.AnyOf) > 0 {
		return f.AnyOf
	}
	return [][]string{f.Path}
}

// authoredAt is where to report a missing field, and whether the author opened a
// branch of it. With one location that is the path; with several it is the branch
// the author actually opened — a resource that says `b:` under an Either("a","b") is missing
// b/size, not a/size — so an editor marks a field the document
// actually has a place for.
func (s *Session) authoredAt(res []string, f FieldRef) ([]string, bool) {
	if len(f.AnyOf) == 0 {
		return f.Path, true
	}
	for _, p := range f.AnyOf {
		if len(p) < 2 {
			continue
		}
		if _, err := s.Get(res, p[:len(p)-1]); err == nil {
			return p, true
		}
	}
	return f.Path, false
}

// alternatives names every location a field may be authored at, for a document
// that opened none of them: "a, b or c".
func alternatives(paths [][]string) string {
	var named []string
	for _, p := range paths {
		if len(p) > 0 {
			named = append(named, strings.Join(p, "/"))
		}
	}
	if len(named) < 2 {
		return strings.Join(named, "")
	}
	return strings.Join(named[:len(named)-1], ", ") + " or " + named[len(named)-1]
}

// oneOf is a field's one location, or "one of" its several.
func oneOf(paths [][]string) string {
	if len(paths) > 1 {
		return "one of " + alternatives(paths)
	}
	return alternatives(paths)
}

// isBlank reports a value that carries no information. Only strings and lists
// can be blank — a false bool or a zero int are legitimate values.
func isBlank(v any) bool {
	switch t := v.(type) {
	case nil:
		return true
	case string:
		return t == ""
	case []string:
		return len(t) == 0
	case []any:
		return len(t) == 0
	}
	return false
}

// requiredNow evaluates a conditional requirement against the resource's current
// values. An absent discriminator means the condition cannot hold — a resource
// with no trigger type owes no trigger-specific field, and saying otherwise
// would flood a half-created resource with issues it cannot act on yet.
func (s *Session) requiredNow(res []string, rf RequiredField) bool {
	// A captured branch is read as a key, not a value: the author selects it by
	// writing it.
	if rf.WhenBranch {
		return s.branchIn(res, rf.WhenBranchAt, rf.WhenIn)
	}
	if rf.Opened != nil {
		v, err := s.Get(res, rf.Opened)
		_, block := v.(map[string]any)
		return err == nil && block
	}
	if rf.When == nil {
		return true
	}
	v, err := s.Get(res, rf.When.Path)
	if err != nil {
		return false
	}
	got, ok := v.(string)
	return ok && engine.WhenIn(rf.WhenIn, got)
}

// branchIn reports whether the resource selected one of `in` at this path, by
// writing it as a key.
func (s *Session) branchIn(res []string, at, in []string) bool {
	v, err := s.Get(res, at)
	if err != nil {
		return false
	}
	block, ok := v.(map[string]any)
	if !ok {
		return false
	}

	if len(in) == 0 {
		return len(block) > 0
	}
	for _, want := range in {
		if _, written := block[want]; written {
			return true
		}
	}
	return false
}

// Location reports where a resource's document lives, the path Serialize returns,
// without flushing or reading it. A resource not written yet is where it will be.
func (s *Session) Location(res []string) (string, error) {
	q, err := s.query(res, nil)
	if err != nil {
		return "", err
	}
	// Resolve as a read so yaseer populates the document's path. An empty
	// document resolves to no value but still has one, so the read error is
	// not fatal.
	var v any
	q.Value(&v)
	if fp := q.FilePath(); fp != "" {
		return strings.TrimPrefix(fp, "/"), nil
	}
	// Not written yet: where it will be, which is where the first write creates it.
	doc, err := s.docPath(res)
	if err != nil {
		return "", err
	}
	return strings.Join(doc, "/") + ".yaml", nil
}

// Serialize flushes pending edits and returns one resource's document: its
// repo-relative path and its exact YAML, comments preserved.
func (s *Session) Serialize(res []string) (path string, data []byte, err error) {
	if err = s.seer.Sync(); err != nil {
		return "", nil, err
	}
	if path, err = s.Location(res); err != nil {
		return "", nil, err
	}
	if data, err = s.fs.ReadFile("/" + path); err != nil {
		return "", nil, err
	}
	return path, data, nil
}

// SetResource makes res's document equal doc with the minimal field writes and
// deletes, so untouched YAML and comments survive; explicit nil writes a null,
// absence deletes. Applied through a fork so a failure leaves nothing half
// written.
// A document that does not parse is replaced whole, its fields written as declared.
func (s *Session) SetResource(res []string, doc map[string]any) error {
	q, err := s.query(res, nil)
	if err != nil {
		return err
	}
	unreadable := q.Unreadable() != nil
	var prevDoc map[string]any
	if !unreadable {
		prev, _ := s.Get(res, nil) // absent resource -> no previous fields, all sets
		prevDoc, _ = prev.(map[string]any)
	}
	var declared [][]string
	if s.bind.FieldValidator != nil {
		declared = s.bind.FieldValidator.Fields(s.resGroup(res))
	}
	ops := diffOps(prevDoc, doc, nil, declared)
	if len(ops) == 0 && !unreadable {
		return nil
	}
	// A fork is already where edits wait to be adopted, and its Merge carries them.
	target := s
	if s.parent == nil {
		if target, err = s.Fork(); err != nil {
			return err
		}
	}
	err = target.replace(res, unreadable, ops)
	if target == s {
		return err
	}
	if err != nil {
		target.Close()
		return err
	}
	return target.Merge()
}

// replace applies ops to res's document, emptied first when it does not parse.
func (s *Session) replace(res []string, unreadable bool, ops []fieldOp) error {
	if unreadable {
		if err := s.writeDocument(res, nil); err != nil {
			return err
		}
	}
	return s.apply(res, ops)
}

// writeDocument replaces res's document with text exactly as given, never reading what
// it held.
func (s *Session) writeDocument(res []string, text []byte) error {
	folder, name, err := s.folderOf(res)
	if err != nil {
		return err
	}
	return folder.WriteDocument(name, text).Commit()
}

// folderOf is the folder res's document sits in, and the document's name there.
func (s *Session) folderOf(res []string) (*yaseer.Query, string, error) {
	doc, err := s.docPath(res)
	if err != nil {
		return nil, "", err
	}
	q := s.seer.Query()
	for _, seg := range doc[:len(doc)-1] {
		q = q.Get(seg)
	}
	return q, doc[len(doc)-1], nil
}

func (s *Session) apply(res []string, ops []fieldOp) error {
	for _, o := range ops {
		var err error
		if o.del {
			err = s.Delete(res, o.path)
		} else {
			err = s.Set(res, o.path, o.value)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type fieldOp struct {
	path  []string
	value any
	del   bool
}

// diffOps is the minimal set/delete ops turning prev into next. Maps recurse;
// arrays and scalars are leaves; keys gone from next become deletes. A key new to a
// document lands where its set puts it, so the sets run in declared's order.
func diffOps(prev, next map[string]any, base []string, declared [][]string) []fieldOp {
	var ops []fieldOp
	at := func(k string) []string { return append(append([]string{}, base...), k) }
	for _, k := range keysInOrder(next, base, declared) {
		nv := next[k]
		if nm, ok := nv.(map[string]any); ok {
			pm, had := prev[k].(map[string]any)
			// An empty block has no leaves to set and is still written: choosing a
			// branch by its key alone is a value.
			if len(nm) == 0 && !had {
				ops = append(ops, fieldOp{path: at(k), value: map[string]any{}})
				continue
			}
			ops = append(ops, diffOps(pm, nm, at(k), declared)...)
			continue
		}
		if pv, had := prev[k]; !had || !sameValue(pv, nv) {
			ops = append(ops, fieldOp{path: at(k), value: nv})
		}
	}
	for _, k := range keysInOrder(prev, base, declared) {
		if _, ok := next[k]; !ok {
			ops = append(ops, fieldOp{path: at(k), del: true})
		}
	}
	return ops
}

// keysInOrder is m's keys in the order declared names the fields under base, then the
// rest by name. A map has none, and a document written from one came out different on
// every run.
func keysInOrder(m map[string]any, base []string, declared [][]string) []string {
	rank := map[string]int{}
	for _, f := range declared {
		if len(f) <= len(base) || !slices.Equal(f[:len(base)], base) {
			continue
		}
		if _, ok := rank[f[len(base)]]; !ok {
			rank[f[len(base)]] = len(rank)
		}
	}
	keys := slices.Collect(maps.Keys(m))
	slices.SortFunc(keys, func(a, b string) int {
		ra, aok := rank[a]
		rb, bok := rank[b]
		switch {
		case aok && bok:
			return cmp.Compare(ra, rb)
		case aok:
			return -1
		case bok:
			return 1
		}
		return strings.Compare(a, b)
	})
	return keys
}

// Move gives a resource a new address — another name, another scope or both — keeping its
// document byte for byte, comments and key order included. A container instance moves
// with everything it holds. The kind does not change, the target must not exist, and the
// scope it moves into must. Every reference the move would break is written again to
// reach the same resource: one naming it or something in it, and a relative one it writes.
func (s *Session) Move(from, to []string) error {
	if err := s.raw(); err != nil {
		return err
	}
	if _, err := s.docPath(from); err != nil {
		return err
	}
	if _, err := s.docPath(to); err != nil {
		return err
	}
	if !s.Exists(from) {
		return fmt.Errorf("session: %q does not exist", strings.Join(from, "/"))
	}
	if s.Exists(to) {
		return fmt.Errorf("session: %q already exists", strings.Join(to, "/"))
	}
	if len(to) > len(from) && slices.Equal(to[:len(from)], from) {
		return fmt.Errorf("session: %q cannot move inside itself", strings.Join(from, "/"))
	}
	if len(from) < 2 || len(to) < 2 || from[len(from)-2] != to[len(to)-2] {
		return fmt.Errorf("session: moving %q to %q changes its kind", strings.Join(from, "/"), strings.Join(to, "/"))
	}
	if scope := to[:len(to)-2]; len(scope) > 0 && !s.Exists(scope) {
		return fmt.Errorf("session: no scope %q to move into", strings.Join(scope, "/"))
	}
	if err := s.validName(to); err != nil {
		return err
	}
	if err := s.seer.Sync(); err != nil {
		return err
	}
	edits, err := s.moveRewrites(from, to)
	if err != nil {
		return err
	}
	if _, field := s.identity(); field != "" {
		if written, err := s.Get(from, []string{field}); err == nil && written == from[len(from)-1] {
			edits = append(edits, edit{res: to, field: []string{field}, value: to[len(to)-1]})
		}
	}
	// A resource is its document, a folder of the same name beside it (a website's
	// assets), or a folder alone (a container): whichever are there move together.
	src, dst := "/"+strings.Join(from, "/"), "/"+strings.Join(to, "/")
	for _, suffix := range []string{".yaml", ""} {
		there, err := fsys.Exists(s.fs, src+suffix)
		if err != nil {
			return err
		}
		if !there {
			continue
		}
		if err := s.fs.MkdirAll(path.Dir(dst+suffix), 0o755); err != nil {
			return err
		}
		if err := copyTree(s.fs, src+suffix, s.fs, dst+suffix); err != nil {
			return err
		}
		if err := s.fs.RemoveAll(src + suffix); err != nil {
			return err
		}
	}
	if err := s.reopen(); err != nil {
		return err
	}
	for _, e := range edits {
		if err := s.Set(e.res, e.field, e.value); err != nil {
			return err
		}
	}
	return s.seer.Sync()
}

// moveRewrites is the references moving from to to would break, written again.
func (s *Session) moveRewrites(from, to []string) ([]edit, error) {
	was, err := s.placeOf(from)
	if err != nil {
		return nil, err
	}
	now, err := s.placeOf(to)
	if err != nil {
		return nil, err
	}
	c, scoped := s.container()
	return s.rewrites(renaming{from: was, to: now, fromAt: from, at: to, scope: scoped && was.kind == c.Group})
}

// SetResourceText makes res's document exactly text, comments and order as written:
// what an editor's YAML mode saves, which SetResource cannot carry, in a fork as in the
// session. Text that parses must be one YAML mapping, or empty. Text that does not parse
// is taken as it is, the way a file that does not is read: the document then fails to
// read, and validating it says where.
func (s *Session) SetResourceText(res []string, text []byte) error {
	if err := oneMapping(text); err != nil {
		return err
	}
	if s.parent != nil {
		return s.writeDocument(res, text)
	}
	at, err := s.Location(res)
	if err != nil {
		return err
	}
	if err := s.seer.Sync(); err != nil {
		return err
	}
	file := "/" + at
	if err := s.fs.MkdirAll(path.Dir(file), 0o755); err != nil {
		return err
	}
	if err := s.fs.WriteFile(file, text, 0o644); err != nil {
		return err
	}
	return s.reopen()
}

// raw refuses a fork: Move writes files rather than edits, and Merge carries only edits
// back to the parent.
func (s *Session) raw() error {
	if s.parent != nil {
		return errors.New("session: a fork cannot move a resource; do it on the session it was forked from")
	}
	return nil
}

// reopen drops what the seer holds of files changed beneath it.
func (s *Session) reopen() error {
	sr, err := yaseer.New(yaseer.VirtualFS(s.fs, "/"))
	if err != nil {
		return err
	}
	s.seer = sr
	return nil
}

// sameValue compares two decoded values in full: a list of blocks is equal only when
// every block is, and a []string equals the []any holding the same strings.
func sameValue(a, b any) bool {
	al, aok := asList(a)
	bl, bok := asList(b)
	if aok || bok {
		return aok && bok && slices.EqualFunc(al, bl, sameValue)
	}
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if aok || bok {
		return aok && bok && maps.EqualFunc(am, bm, sameValue)
	}
	return a == b
}

func asList(v any) ([]any, bool) {
	switch t := v.(type) {
	case []any:
		return t, true
	case []string:
		out := make([]any, len(t))
		for i, s := range t {
			out[i] = s
		}
		return out, true
	}
	return nil, false
}

// Kinds lists the resource kinds this DSL defines. A consumer that routes on a
// kind STRING — a UI rendering whatever its route names — reads the vocabulary
// here instead of keeping its own kind table beside the schema.
func (s *Session) Kinds() []Kind {
	if s.bind.Layout == nil {
		return nil
	}
	return s.bind.Layout.Kinds()
}

// kind resolves a kind name to its Kind: by Group (canonical) or by the declared
// singular, case-insensitively. Unknown names error listing what is valid, so a
// typo'd route never silently addresses a directory the DSL never defined.
func (s *Session) kind(name string) (Kind, error) {
	kinds := s.Kinds()
	for _, k := range kinds {
		if k.Group == name {
			return k, nil
		}
	}
	lower := strings.ToLower(name)
	for _, k := range kinds {
		if k.Name != "" && k.Name == lower {
			return k, nil
		}
	}
	valid := make([]string, 0, len(kinds))
	for _, k := range kinds {
		valid = append(valid, k.Group)
	}
	if len(valid) == 0 {
		return Kind{}, errors.New("session: no layout wired, so no kinds are known")
	}
	return Kind{}, fmt.Errorf("session: unknown kind %q (have %s)", name, strings.Join(valid, ", "))
}

// container is the kind whose instances hold resources of their own — the scope
// a scoped address is nested under.
func (s *Session) container() (Kind, bool) {
	for _, k := range s.Kinds() {
		if k.Container {
			return k, true
		}
	}
	return Kind{}, false
}

// Root is the address of the config's own root document — the one resource with
// no kind above it. A caller that wants to edit it should ask for it rather than
// spell the document name, which is the DSL's to choose.
func (s *Session) Root() []string {
	if s.bind.Layout == nil {
		return nil
	}
	return []string{s.bind.Layout.RootDoc()}
}

// Address is the canonical address of one resource by kind, inside the scope the path
// in names. A container kind is addressed like any other, a scope inside a scope included.
// An empty path means the root scope.
func (s *Session) Address(kind, name, in string) ([]string, error) {
	k, err := s.kind(kind)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return nil, fmt.Errorf("session: a %s needs a name", k.Group)
	}
	scope, err := s.scopePath(in)
	if err != nil {
		return nil, err
	}
	return append(scope, k.Group, name), nil
}

// scopePath is the address of the scope the path in names. Scopes nest, so in is a path:
// "shop/local" is two of them, and taking it as one named a scope literally called
// "shop/local" that exists nowhere. An empty path is the root, and a leading "/" says
// the same path from it.
func (s *Session) scopePath(in string) ([]string, error) {
	in = strings.TrimPrefix(in, "/")
	if in == "" {
		return []string{}, nil
	}
	c, ok := s.container()
	if !ok {
		return nil, fmt.Errorf("session: this DSL has no container kind to scope %q under", in)
	}
	out := []string{}
	for _, level := range strings.Split(in, "/") {
		if level == "" {
			return nil, fmt.Errorf("session: %q is not a scope path", in)
		}
		out = append(out, c.Group, level)
	}
	return out, nil
}

// Names lists a kind's instances in the scope the path in names, as Address reads it:
// the root when in is empty. A scope holding none of the kind lists none.
func (s *Session) Names(kind, in string) ([]string, error) {
	k, err := s.kind(kind)
	if err != nil {
		return nil, err
	}
	scope, err := s.scopePath(in)
	if err != nil {
		return nil, err
	}
	names, err := s.List(append(scope, k.Group))
	if err != nil {
		return []string{}, nil
	}
	return names, nil
}

// Exists reports whether a resource is already in the config — what tells an
// editor "this is a new resource" without consulting a file listing. It asks the
// resource's own group, so a container instance counts as existing as soon as
// its directory does, even before it has a document.
func (s *Session) Exists(res []string) bool {
	if _, err := s.docPath(res); err != nil {
		return false
	}
	if len(res) == 1 { // the root document
		_, err := s.Get(res, nil)
		return err == nil
	}
	names, err := s.List(res[:len(res)-1])
	if err != nil {
		return false
	}
	return slices.Contains(names, res[len(res)-1])
}

// ResourceAt maps a repo-relative YAML path to its canonical resource address;
// ok is false for anything not a resource document under the layout:
//
//	<root>.yaml                     -> [rootDoc]
//	<kind>/x.yaml                   -> [<kind>, x]
//	<scope>/a/<leaf>.yaml           -> [<scope>, a]
//	<scope>/a/<kind>/x.yaml         -> itself
func (s *Session) ResourceAt(filePath string) ([]string, bool) {
	l := s.bind.Layout
	if l == nil {
		return nil, false
	}
	// ".yaml" only — that is the sole extension yaseer reads or writes, so any
	// other spelling names a file this session can never round-trip.
	stem, ok := strings.CutSuffix(strings.TrimPrefix(filePath, "/"), ".yaml")
	if !ok {
		return nil, false
	}
	segs := strings.Split(stem, "/")
	if slices.Contains(segs, "") {
		return nil, false
	}
	if len(segs) == 1 {
		return segs, segs[0] == l.RootDoc()
	}
	if !s.hasGroup(segs[0]) {
		return nil, false
	}
	// Peel the scopes off the front, however many there are: a file two scopes deep
	// is still a resource, and reading only four segments called it nothing.
	rest := segs
	for len(rest) >= 2 && l.ContainerDoc(rest[0]) != "" {
		rest = rest[2:]
	}
	switch len(rest) {
	case 0: // <container>/<instance>.yaml: a scope's document lives inside its directory, never beside it
		return nil, false
	case 1: // .../<container>/<instance>/<containerDoc> addresses the scope itself
		if len(segs) == len(rest) {
			return nil, false
		}
		return segs[:len(segs)-1], rest[0] == l.ContainerDoc(segs[len(segs)-3])
	case 2:
		return segs, s.hasGroup(rest[0]) && l.ContainerDoc(rest[0]) == ""
	}
	return nil, false
}

// hasGroup reports whether name is a group the DSL declares.
func (s *Session) hasGroup(name string) bool {
	for _, k := range s.Kinds() {
		if k.Group == name {
			return true
		}
	}
	return false
}

// Generate mints a value for one of a resource's generated fields, mixing in the
// address and any seed; the generator supplies its own entropy, so uniqueness
// never depends on the seed.
func (s *Session) Generate(res, field []string, seed ...any) (string, error) {
	if s.bind.Generator == nil {
		return "", errors.New("session: no generator wired")
	}
	if _, err := s.docPath(res); err != nil {
		return "", err
	}
	kind := s.bind.Generator.GeneratedBy(s.resGroup(res), field)
	if kind == "" {
		return "", fmt.Errorf("session: %q is not a generated field", strings.Join(field, "/"))
	}
	return s.bind.Generator.Generate(kind, append(seed, strings.Join(res, "/"))...)
}

// resGroup is the resource-kind name in a resource address: res[len-2] — the
// folder above the instance name, whether or not the address is
// scoped. A container instance's explicit leaf-suffixed address, at any depth,
// names the CONTAINER, not the instance ([<scope>, x, <leaf>] ->
// "<scope>"), so partial validation of a container instance works either way.
func (s *Session) resGroup(res []string) string {
	if l := s.bind.Layout; l != nil && len(res) >= 3 && res[len(res)-1] == l.ContainerDoc(res[len(res)-3]) {
		return res[len(res)-3]
	}
	if len(res) < 2 {
		return ""
	}
	return res[len(res)-2]
}

// Complete returns completion candidates for a field's value matching partial
// (case-insensitive prefix): enum members, and for a reference the target
// group's instances in scope. An unknown field is an error; (nil, nil) when
// completion is not wired.
func (s *Session) Complete(res, field []string, partial string) ([]string, error) {
	if s.bind.Completer == nil {
		return nil, nil
	}
	group := s.resGroup(res)
	fv, found := s.bind.Completer.Field(group, field)
	// A field naming an entry of a keyed group is that entry's own key, which may stay
	// what it is.
	own := ""
	if !found && len(field) > 0 {
		if keyed, ok := s.bind.Completer.Field(group, field[:len(field)-1]); ok && keyed.Key {
			fv, found, own, field = keyed, true, field[len(field)-1], field[:len(field)-1]
		}
	}
	if !found {
		return nil, fmt.Errorf("unknown field %q on %q", strings.Join(field, "/"), group)
	}
	cands := append([]string{}, fv.Values...)
	if fv.Ref != nil {
		if k, ok := s.refKind(res, *fv.Ref); ok && fv.Key {
			held, _ := s.Get(res, field)
			taken, _ := held.(map[string]any)
			for _, name := range s.namesIn(s.ownScope(res), k.Group) {
				if _, written := taken[name]; !written || name == own {
					cands = append(cands, name)
				}
			}
		} else if ok {
			cands = append(cands, s.refPaths(res, k, partial)...)
		}
	}
	return filterPrefix(cands, partial), nil
}

// refKind is the kind ref names from res: its own, or the one its KindFrom field holds.
func (s *Session) refKind(res []string, ref Reference) (Kind, bool) {
	name := ref.Group
	if name == "" {
		name = s.stringAt(res, ref.KindFrom)
	}
	if name == "" {
		return Kind{}, false
	}
	k, err := s.kind(name)
	return k, err == nil
}

// refPaths is what a reference of kind k written in res may say next, given the path
// typed so far: each name in the scope its directory names, and each scope below that
// one with a "/" after it, both spelled with that directory in front. With nothing
// typed yet in a scope of its own, it is "/" too, the root, when something of k
// sits outside that scope.
func (s *Session) refPaths(res []string, k Kind, partial string) []string {
	dir := ""
	if cut := strings.LastIndex(partial, "/"); cut >= 0 {
		dir = partial[:cut+1]
	}
	own := s.ownScope(res)
	scope, _ := engine.RefPath(own, dir+"x")
	var out []string
	for _, name := range s.namesIn(scope, k.Group) {
		out = append(out, dir+name)
	}
	c, scoped := s.container()
	if scoped {
		for _, name := range s.namesIn(scope, c.Group) {
			out = append(out, dir+name+"/")
		}
	}
	if dir == "" && own != "" && scoped && s.heldOutside(own, "", k.Group, c.Group) {
		out = append(out, "/")
	}
	return out
}

// heldOutside says whether scope, or a scope below it, holds an instance of group
// without being own or below own.
func (s *Session) heldOutside(own, scope, group, container string) bool {
	if scope == own {
		return false
	}
	if len(s.namesIn(scope, group)) > 0 {
		return true
	}
	for _, name := range s.namesIn(scope, container) {
		below := name
		if scope != "" {
			below = scope + "/" + name
		}
		if s.heldOutside(own, below, group, container) {
			return true
		}
	}
	return false
}

// namesIn is every instance of group in one scope, a slash path with "" the root.
func (s *Session) namesIn(scope, group string) []string {
	at, err := s.scopePath(scope)
	if err != nil {
		return nil
	}
	names, err := s.List(append(at, group))
	if err != nil {
		return nil
	}
	return names
}

// stringAt is the string res holds at field, "" when it holds none there.
func (s *Session) stringAt(res, field []string) string {
	if len(field) == 0 {
		return ""
	}
	v, err := s.Get(res, field)
	if err != nil {
		return ""
	}
	str, _ := v.(string)
	return str
}

// ownScope is the scope res sits in, as a slash path: the instance names of the
// container levels its address passes through.
func (s *Session) ownScope(res []string) string {
	l := s.bind.Layout
	if l == nil {
		return ""
	}
	var levels []string
	for rest := res; len(rest) >= 2 && l.ContainerDoc(rest[0]) != ""; rest = rest[2:] {
		levels = append(levels, rest[1])
	}
	return strings.Join(levels, "/")
}

func filterPrefix(cands []string, partial string) []string {
	if partial == "" {
		return cands
	}
	p := strings.ToLower(partial)
	out := make([]string, 0, len(cands))
	for _, c := range cands {
		if strings.HasPrefix(strings.ToLower(c), p) {
			out = append(out, c)
		}
	}
	return out
}

// Save flushes the session and writes its config out under dir in dst.
func (s *Session) Save(dst fsys.FS, dir string) error {
	if err := s.seer.Sync(); err != nil {
		return err
	}
	return copyTree(s.fs, "/", dst, dir)
}

// Fork opens a copy-on-write child over this session: edits land in an overlay,
// leaving the parent untouched until Merge. Validate the child, then Merge to
// adopt its changes (or discard it). The parent must not be edited until then.
func (s *Session) Fork() (*Session, error) {
	if err := s.seer.Sync(); err != nil {
		return nil, err
	}
	// The fork edits a CoW over the parent (its own validate working-fs), and
	// records every commit in an in-memory op-log (the WAL) — that log, not the
	// files, is what Merge replays onto the parent.
	cow := fsys.NewCoW(s.fs)
	sr, err := yaseer.New(yaseer.VirtualFS(cow, "/"), yaseer.WithInMemWAL())
	if err != nil {
		return nil, err
	}
	return &Session{fs: cow, seer: sr, bind: s.bind, parent: s}, nil
}

// Merge replays the fork's in-memory op-log onto the parent seer — no file
// copying, the parent stays live and consistent — then flushes the parent to its
// filesystem. After Merge the fork is spent.
func (s *Session) Merge() error {
	if s.parent == nil {
		return errors.New("session: not a fork")
	}
	if err := s.seer.Sync(); err != nil { // flush any pending fork edits into the WAL
		return err
	}
	if err := s.parent.seer.ReplayWal(s.seer.WAL()); err != nil {
		return err
	}
	return s.parent.seer.Sync()
}

// Close releases the session. The in-memory filesystem is then garbage-collected.
func (s *Session) Close() { s.seer = nil }

// copyTree copies the subtree at srcDir in src into dst rooted at dstDir.
func copyTree(src fsys.FS, srcDir string, dst fsys.FS, dstDir string) error {
	if srcDir == "" {
		srcDir = "/"
	}
	return fsys.Walk(src, srcDir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, srcDir)
		target := path.Join(dstDir, rel)
		if info.IsDir() {
			return dst.MkdirAll(target, 0o755)
		}
		data, err := src.ReadFile(p)
		if err != nil {
			return err
		}
		if err := dst.MkdirAll(path.Dir(target), 0o755); err != nil {
			return err
		}
		return dst.WriteFile(target, data, 0o644)
	})

}
