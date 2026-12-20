// Package interp is the generic tcc interpreter: compile and decompile, and the
// schema-driven transform drivers, parameterized by an injected schema and its
// root. It does not import the schema package, which imports this one, so
// the dependency is one-way; pkg/tcc/taubyte/v2/schema re-exposes the API.
package interp

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/taubyte/tau/pkg/fsys"
	"github.com/taubyte/tau/pkg/tcc/engine"
	"github.com/taubyte/tau/pkg/tcc/object"
	"github.com/taubyte/tau/pkg/tcc/transform"
	yaseer "github.com/taubyte/tau/pkg/yaseer"
)

type Object = object.Object[object.Refrence]

type NextValidation = engine.NextValidation

type Compiler struct {
	seerOptions []yaseer.Option
	env         Env
	// varValues is, per variable, the closed set of values the source's documents may
	// suffix a key with — which is not the same question as what the variables ARE for
	// the compile being run. See WithVariable.
	varValues   map[string][]string
	compileRoot *engine.Node
	engine      engine.Engine

	// Where the config is READ from, kept so a lowered view can be layered over it
	// without the caller having to say twice where the source is. See view.go.
	schema   engine.Schema
	baseFs   fsys.FS
	basePath string
	layout   Layout

	// loweredView is the in-memory filesystem the last Compile lowered over — nil until
	// lower() runs, and nil again for a source that declares no lowering. It is the
	// compile's own working copy, kept rather than rebuilt, so a caller asking "what did
	// this actually write" sees the same documents the compile read back, not a second
	// guess at them. See LoweredFS.
	loweredView fsys.FS

	// mounted is every answered Mount, keyed by the mount point tcc asked for. Empty
	// on a source that delegates nothing, which is every source until one says
	// `source.config` — see mount.go.
	mounted map[string]filled

	// mounter answers Mounts during the compile, so a caller makes one call. nil
	// when a caller drives the two passes itself. See mount.go.
	mounter Mounter
	// mountedOnce guards mountAll: the discovery pass must run once, and it is a
	// compile, so re-entering it would not terminate.
	mountedOnce bool

	// from is the commit each answered fill was read at, keyed by mount point. It is
	// what makes "this block came from there" a fact rather than a claim.
	from map[string]string

	// parsed is every document this compile has parsed, and loads what its engine loaded
	// of them, both shared with the compile over its lowered view, which reads most of
	// the same documents again. nil when the passes share nothing: WithSeparatePasses.
	parsed *yaseer.Parsed
	loads  *engine.Loads

	// loweredSchema and loweredRoot are what the second pass reads, when the caller
	// holds them already. See WithLowered.
	loweredSchema engine.Schema
	loweredRoot   *engine.Node
}

const DefaultBranch = "main"

// New builds a Compiler bound to a schema and its CompileRoot node, supplied by the
// caller so this package never imports a vocabulary.
func New(schema engine.Schema, compileRoot *engine.Node, options ...Option) (c *Compiler, err error) {
	c = &Compiler{
		env:         Env{"branch": DefaultBranch},
		compileRoot: compileRoot,
		schema:      schema,
		parsed:      yaseer.NewParsed(),
		loads:       engine.NewLoads(),
	}
	if compileRoot != nil {
		if cycles := loweringCycles(compileRoot); len(cycles) > 0 {
			return nil, fmt.Errorf("interp: lowerings cycle: %s", strings.Join(cycles, "; "))
		}
	}

	for _, option := range options {
		if err := option(c); err != nil {
			return nil, err
		}
	}

	// Every answered fill is merged before the engine is built, so the loader reads
	// one tree. Merged here only when the caller answered by hand; with a mounter,
	// mountAll merges once, since merging in both places would layer a view over a
	// view.
	if len(c.mounted) > 0 && c.mounter == nil {
		view, from, mErr := c.mountedView()
		if mErr != nil {
			return nil, mErr
		}
		c.seerOptions = []yaseer.Option{yaseer.VirtualFS(view, "/")}
		c.baseFs, c.basePath = view, "/"
		c.from = from
	}

	c.engine, err = c.newEngine()
	if err != nil {
		return nil, err
	}

	return c, nil
}

// newEngine reads the documents seerOptions name, through what this compile has
// parsed and loaded. The DECLARED values travel with the engine because the loader
// needs them whichever binding is being read. WHAT is bound is an argument to CompileFor.
func (c *Compiler) newEngine() (engine.Engine, error) {
	options := slices.Clone(c.seerOptions)
	if c.parsed != nil {
		options = append(options, yaseer.ReadOnly(c.parsed))
	}
	return engine.NewSharing(c.schema, c.varValues, c.loads, options...)
}

// Compile is the configuration as it runs: some kinds are rewritten at compile
// time, so compiling means lowering.
func (c *Compiler) Compile(ctx context.Context) (Object, []NextValidation, error) {
	return c.CompileFor(ctx, c.bound())
}

// CompileFor is Compile under one BINDING — see AuthoredFor.
func (c *Compiler) CompileFor(ctx context.Context, b engine.Bound) (Object, []NextValidation, error) {
	if err := c.mountAll(ctx); err != nil {
		return nil, nil, err
	}
	obj, validations, err := c.AuthoredFor(ctx, b)
	if err != nil {
		return obj, validations, err
	}
	obj, validations, err = c.loweredFor(ctx, b, obj, validations)
	if err != nil {
		return obj, validations, err
	}
	return c.finish(obj, validations)
}

// AuthoredAndCompiled is Authored and Compile from one read of the documents: what runs
// is lowered from what was written, so a caller that shows one and audits the other
// need not read the source twice. The validations are the authored ones.
func (c *Compiler) AuthoredAndCompiled(ctx context.Context) (authored, compiled Object, validations []NextValidation, err error) {
	if err := c.mountAll(ctx); err != nil {
		return nil, nil, nil, err
	}
	b := c.bound()
	authored, validations, err = c.AuthoredFor(ctx, b)
	if err != nil {
		return nil, nil, nil, err
	}
	compiled, _, err = c.loweredFor(ctx, b, authored, validations)
	// Nothing lowered, so the compile would write its inlined files into what was
	// authored: it gets a reading of its own.
	if err == nil && compiled == authored {
		compiled, _, err = c.AuthoredFor(ctx, b)
	}
	if err == nil {
		compiled, _, err = c.finish(compiled, nil)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	return authored, compiled, validations, nil
}

// loweredFor is the authored object as it runs, which is itself when the schema lowers
// nothing.
func (c *Compiler) loweredFor(ctx context.Context, b engine.Bound, obj Object, validations []NextValidation) (Object, []NextValidation, error) {
	if !UsesLowering(c.compileRoot) {
		return obj, validations, nil
	}
	return c.lowerFor(ctx, b, obj, validations)
}

func (c *Compiler) finish(obj Object, validations []NextValidation) (Object, []NextValidation, error) {
	// The files the document points at, read in after lowering: lowerFor rebuilds the
	// object from the documents, discarding anything written before it.
	if err := c.inlineFiles(obj); err != nil {
		return obj, validations, err
	}

	// Where each delegated block came from, recorded last so it survives the
	// lowering, so a consumer can say which commit is served from the object alone.
	if err := c.recordMounts(obj); err != nil {
		return nil, nil, err
	}

	// What the mechanisms produced, rechecked from the declarations alone.
	if err := incoherent(c.shape(), obj.Flat()); err != nil {
		return nil, nil, err
	}
	return obj, validations, nil
}

// shape is the root a compiled object has: the lowered one, for a schema that lowers.
func (c *Compiler) shape() *engine.Node {
	switch {
	case c.loweredRoot != nil:
		return c.loweredRoot
	case UsesLowering(c.compileRoot):
		return LoweredRoot(c.compileRoot)
	}
	return c.compileRoot
}

// bound is the compile variables' values: the compile environment narrowed to
// the keys the schema root declares as variables, so interp spells no variable
// name.
func (c *Compiler) bound() engine.Bound {
	names := engine.VariablesOf(c.compileRoot)
	if len(names) == 0 || len(c.env) == 0 {
		return nil
	}
	var b engine.Bound
	for _, name := range names {
		value, set := c.env[name]
		if !set || value == "" {
			continue
		}
		if b == nil {
			b = engine.Bound{}
		}
		b[name] = value
	}
	return b
}

// LoweredFS is the in-memory filesystem the last Compile lowered over — every document a
// lowering relocated or produced, exactly as the second pass read it back. nil before a
// Compile runs, and nil after one for a source that declares no lowering: there is
// nothing here Authored did not already show.
func (c *Compiler) LoweredFS() fsys.FS {
	return c.loweredView
}

// Authored is the configuration AS IT WAS WRITTEN, with no lowering applied. It is what
// an editor shows and what a lowering is computed from; everything else wants Compile.
func (c *Compiler) Authored(ctx context.Context) (Object, []NextValidation, error) {
	return c.AuthoredFor(ctx, c.bound())
}

// AuthoredFor is Authored under one binding: the documents are parsed once and
// read once per binding.
func (c *Compiler) AuthoredFor(ctx context.Context, b engine.Bound) (Object, []NextValidation, error) {
	obj, err := c.engine.ProcessFor(b)
	if err != nil {
		return nil, nil, err
	}

	transformCtx := transform.NewContext[object.Refrence](ctx)
	result, err := transform.Pipe(
		transformCtx,
		obj,
		compilePipe(c.compileRoot, c.env)...,
	)
	if err != nil {
		return nil, nil, err
	}

	validationsStore := transformCtx.Store().Validators()
	return result, inOrder(validationsStore.Get()), nil
}

// inOrder is validations sorted by everything each says, so a compile lists them the
// same way every time: the drivers emit them in the order maps hand them over.
func inOrder(validations []NextValidation) []NextValidation {
	if len(validations) < 2 {
		return validations
	}
	keys := make([]string, len(validations))
	order := make([]int, len(validations))
	for i, v := range validations {
		keys[i] = v.Key + "\x00" + v.Validator + "\x00" + fmt.Sprint(v.Value) + "\x00" + fmt.Sprint(v.Context)
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return strings.Compare(keys[a], keys[b]) })
	out := make([]NextValidation, len(validations))
	for i, at := range order {
		out[i] = validations[at]
	}
	return out
}

// Validate runs the full compile pipeline only for its diagnostics: load and
// referential-integrity errors as err, plus the deferred external checks the
// caller must still run. It is the one whole-config validator, since the
// generated structs model the compiled shape.
func (c *Compiler) Validate(ctx context.Context) ([]NextValidation, error) {
	_, validations, err := c.Compile(ctx)
	return validations, err
}

// compilePipe assembles the transform pipeline from what the schema root actually
// declares, so a schema that doesn't use a feature doesn't pay for its pass. The
// CompileDriver always runs; the rest are gated on generic predicates over the
// root's DSL annotations.
func compilePipe(root *engine.Node, env Env) []transform.Transformer[object.Refrence] {
	pipe := []transform.Transformer[object.Refrence]{
		newCompileDriver(root, env),
	}

	refs := usesRefs(root)
	log := &edgeLog{}
	if refs {
		pipe = append(pipe, resolveRefsInto(root, log))
	}

	// The chroot wraps the compiled tree under ObjectKey so a sibling (the index subtree,
	// the lowering record) does not read as a resource group.
	enveloped := UsesIndexing(root) || UsesLowering(root)
	if enveloped {
		pipe = append(pipe, chrootEnvelope())
	}
	if UsesIndexing(root) {
		pipe = append(pipe, NewIndexDriver(root, env["branch"]))
	}
	// What the references resolved to sits beside the compiled tree, so it needs the envelope.
	if refs && enveloped {
		pipe = append(pipe, &recordResolved{log: log})
	}

	return pipe
}
