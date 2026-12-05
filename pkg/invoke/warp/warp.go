// Package warp runs a JavaScript or Python function on warp in the worker's own
// process, as pkg/invoke/wasm runs a component on wazy. The package declares which,
// and its entry module, and the archive's manifest carries both.
//
// An instance is one engine with its own arena, serving one request at a time;
// concurrency comes from the pool. Module state persists across requests, as per
// isolate on Workers, and an instance only runs one revision of one resource.
// `execution/memory` is the arena cap and `execution/timeout` the deadline; a call
// hitting either retires the instance.
//
// JavaScript is the Workers shape: the entry's default export (or the one
// `execution/call` names) is an object with `fetch(request, env, ctx)`. The prelude
// supplies Request, Response, Headers, TextEncoder, TextDecoder and console. A host
// capability written as a host module is an ES module the function imports by its
// WIT name (`import { get } from "taubyte:secret/vault"`), with jco's binding
// profile; `env` is empty. `ctx.waitUntil` keeps the instance checked out until its
// work settles or the deadline hits. The deadline is armed three ways until warp
// bounds its job drains: automatic drains at the end of each outermost call,
// RunContext per request, and a timer interrupt (a fired timer retires the
// instance even if the call finished).
//
// Python is the same shape as Cloudflare's Python Workers: the entry module's
// `on_fetch(request)` (or the function `execution/call` names), plain or async,
// returns a Response. The `tau` module supplies Request, Response and Headers. A
// host module is imported as componentize-py names it
// (`from wit_world.imports import vault`).
//
// Nothing of the host reaches a tenant: no nodejs Registry and no `process` in
// JavaScript, every specifier the archive does not hold refused; and in Python
// no filesystem but the archive, read-only, no environment and no sockets.
package warp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/samyfodil/warp/hostmod"
	engine "github.com/samyfodil/warp/js"

	_ "embed"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/pkg/invoke/warp/archive"
	"github.com/taubyte/tau/pkg/specs"
)

// Name is the string the config vocabulary uses for this tier.
const Name = specs.PackageTypeWarp

// The settings this tier reads, spelled as the vocabulary spells them.
const (
	// SettingCall names the export the handler is. Empty is DefaultExport.
	SettingCall = specs.WorkloadBlockKeyExecutionCall

	// SettingImplements is which host interface the function was written
	// against. This tier serves the handler and refuses the rest by name.
	SettingImplements = specs.WorkloadBlockKeyImplements
)

// WorldHandler is the one host interface this tier serves: a request in, a
// response out.
const WorldHandler = specs.WorkloadBlockImplementsHandler

// DefaultExport is the export a Workers module is: `export default { fetch }`.
const DefaultExport = "default"

// DefaultFunction is the function a Python module answers with.
const DefaultFunction = "on_fetch"

// DefaultMemory is the arena of a spec that sets no `execution/memory`: the
// engine's own default.
const DefaultMemory = 256 << 20

// maxStack is the call-stack budget a realm gets, out of its arena. The
// engine's default is 1/2048 of the arena, 32 KiB at a 64 MiB limit, which
// ordinary library code overflows; V8's is about 1 MiB.
const maxStack = 1 << 20

var (
	ErrNoAssets    = errors.New("warp: nothing to fetch an archive from")
	ErrNoArtifact  = errors.New("warp: the spec names no artifact")
	ErrUnknownMode = errors.New("js: unknown engine mode")
	ErrNoRoom      = errors.New("warp: an archive ceiling must be positive")

	// ErrUnsupportedWorld is a function written against a host interface this
	// tier does not serve yet.
	ErrUnsupportedWorld = errors.New("warp: this tier serves the handler interface and no other yet")

	// ErrNoMounts is a function that declared a filesystem. An instance has
	// none it may write, so what it wrote would vanish with the instance.
	ErrNoMounts = errors.New("warp: an instance is given no filesystem of its own, and the workload declared a mount")

	// ErrNoSecrets is a tier composed with nothing to read a secret with.
	ErrNoSecrets = errors.New("warp: nothing to read a secret with")

	// ErrNoHandler is an entry module that does not export a handler.
	ErrNoHandler = errors.New("warp: the entry exports no handler")

	// ErrEngine is the engine refusing to start a realm.
	ErrEngine = errors.New("warp: the engine did not start")

	// ErrDeadline is a call that ran past its deadline. The instance is retired.
	ErrDeadline = errors.New("warp: the call ran past its deadline")

	// ErrOutOfMemory is a call that ran out of arena. The instance is retired.
	ErrOutOfMemory = errors.New("warp: the instance ran out of memory")
)

// Mode is how the JavaScript engine runs code: warp's three tiers.
type Mode string

const (
	// ModeBytecode interprets. It is the only mode on an arch with no native
	// backend.
	ModeBytecode Mode = "bytecode"

	// ModeNative links machine code for every function of a module as the
	// module first runs.
	ModeNative Mode = "native"

	// ModeJIT links machine code only for the functions that go hot, and runs
	// the rest as bytecode.
	ModeJIT Mode = "native+jit"
)

// DefaultNativeMode is what an arch with a native backend runs when no mode is
// named. Provisional: chosen on request-path and warm-up numbers, not code speed.
const DefaultNativeMode = ModeJIT

// DefaultMode is DefaultNativeMode where the engine has a native backend for
// this arch, and bytecode elsewhere.
func DefaultMode() Mode {
	if engine.NativeSupported() {
		return DefaultNativeMode
	}
	return ModeBytecode
}

func (m Mode) options() []engine.Option {
	switch m {
	case ModeNative:
		return nil
	case ModeJIT:
		return []engine.Option{engine.WithJIT()}
	}
	return []engine.Option{engine.WithInterpreterOnly()}
}

// Assets is where a built archive is fetched from.
type Assets interface {
	Read(ctx context.Context, id string) (io.ReadCloser, error)
}

//go:embed prelude.js
var preludeSource string

// preludeName is the file name the prelude's stack frames report.
const preludeName = "tau:prelude"

// Runtime is the warp tier.
type Runtime struct {
	assets Assets
	mode   Mode

	// maxArchive bounds an archive, packed and unpacked.
	maxArchive int64

	// prelude is compiled once and run in every realm.
	prelude *engine.Program

	// output is where a function's console goes, per workload: one writer for
	// the whole tier would interleave every function on the node.
	output func(spec invoke.Spec) (stdout, stderr io.Writer)

	warn func(format string, args ...any)

	secrets secret.Reader

	// realm installs more into each realm before its bundle runs. Only tests
	// set it, to give a handler a host-async call to wait on.
	realm func(*engine.Runtime) error
}

var _ invoke.Runtime = (*Runtime)(nil)

// Option configures a Runtime.
type Option func(*Runtime)

// WithMode picks the engine mode; empty is DefaultMode. A native mode on an
// arch with no native backend runs bytecode, and Mode reports that.
func WithMode(m Mode) Option {
	return func(r *Runtime) { r.mode = m }
}

// WithMaxArchive bounds the archive this tier fetches and what it unpacks to,
// so a member that claims to be small and inflates to gigabytes is refused
// rather than read. Default DefaultMaxArchive.
func WithMaxArchive(bytes int64) Option {
	return func(r *Runtime) { r.maxArchive = bytes }
}

// WithOutput is where a function's console goes, chosen per workload:
// console.log, info, debug and trace to stdout, warn and error to stderr. A nil
// function, or a nil writer, discards.
func WithOutput(sink func(spec invoke.Spec) (stdout, stderr io.Writer)) Option {
	return func(r *Runtime) { r.output = sink }
}

// WithWarn is where this tier says what an operator has to know but that is
// not a reason to refuse a workload.
func WithWarn(warn func(format string, args ...any)) Option {
	return func(r *Runtime) { r.warn = warn }
}

// New builds the tier, its functions reading their secrets through secrets.
func New(assets Assets, secrets secret.Reader, opts ...Option) (*Runtime, error) {
	if assets == nil {
		return nil, ErrNoAssets
	}
	if secrets == nil {
		return nil, ErrNoSecrets
	}
	r := &Runtime{assets: assets, secrets: secrets, mode: DefaultMode(), maxArchive: DefaultMaxArchive}
	for _, apply := range opts {
		apply(r)
	}
	if r.mode == "" {
		r.mode = DefaultMode()
	}
	switch r.mode {
	case ModeBytecode:
	case ModeNative, ModeJIT:
		if !engine.NativeSupported() {
			r.say("js: %s has no native backend on this arch; running bytecode", r.mode)
			r.mode = ModeBytecode
		}
	default:
		return nil, fmt.Errorf("%w: %q (want %s, %s or %s)", ErrUnknownMode, r.mode, ModeBytecode, ModeNative, ModeJIT)
	}
	if r.maxArchive <= 0 {
		return nil, fmt.Errorf("%w: %d bytes", ErrNoRoom, r.maxArchive)
	}

	prelude, err := engine.Compile(preludeName, preludeSource)
	if err != nil {
		return nil, fmt.Errorf("js: the prelude does not compile: %w", err)
	}
	r.prelude = prelude
	return r, nil
}

func (r *Runtime) Name() string { return Name }

// Mode is the mode this tier runs realms in, after any fallback to bytecode.
func (r *Runtime) Mode() Mode { return r.mode }

func (r *Runtime) say(format string, args ...any) {
	if r.warn != nil {
		r.warn(format, args...)
	}
}

// Start fetches an archive, starts an engine in the entry's language, runs the
// entry module and finds its handler. Its latency IS the cold start.
func (r *Runtime) Start(ctx context.Context, spec invoke.Spec) (invoke.Instance, error) {
	if spec.Runtime != "" && spec.Runtime != Name {
		return nil, fmt.Errorf("%w: %s runs on the %q tier, and this is the %s tier",
			invoke.ErrNoRuntime, spec.Name, spec.Runtime, Name)
	}
	if spec.Artifact == "" {
		return nil, fmt.Errorf("%w: %s", ErrNoArtifact, spec.Name)
	}
	if world := spec.Settings[SettingImplements]; world != "" && world != WorldHandler {
		return nil, fmt.Errorf("%w: %s is %q", ErrUnsupportedWorld, spec.Name, world)
	}
	if mounted := spec.Mounted(); len(mounted) > 0 {
		return nil, fmt.Errorf("%w: %s wants %s", ErrNoMounts, spec.Name, mounted[0].Label)
	}
	r.unserved(spec)

	b, err := r.fetch(ctx, spec.Artifact)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", spec.Name, err)
	}

	export := spec.Settings[SettingCall]
	// Neither is returned directly: a nil pointer in an Instance is not nil.
	if b.lang == archive.Python {
		if export == "" {
			export = DefaultFunction
		}
		inst, err := r.startPython(ctx, spec, b, export)
		if err != nil {
			return nil, err
		}
		return inst, nil
	}
	if export == "" {
		export = DefaultExport
	}
	inst, err := r.instantiate(ctx, spec, b, export)
	if err != nil {
		return nil, err
	}
	return inst, nil
}

func (r *Runtime) fetch(ctx context.Context, artifact string) (*bundle, error) {
	content, err := r.assets.Read(ctx, artifact)
	if err != nil {
		return nil, fmt.Errorf("warp: fetching %s: %w", artifact, err)
	}
	defer content.Close()

	data, err := io.ReadAll(io.LimitReader(content, r.maxArchive+1))
	if err != nil {
		return nil, fmt.Errorf("warp: reading %s: %w", artifact, err)
	}
	if int64(len(data)) > r.maxArchive {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrBadArchive, artifact, r.maxArchive)
	}
	return readBundle(data, r.maxArchive)
}

// modules is spec's host modules, one registry per realm since each closes over
// what its spec is granted.
func (r *Runtime) modules(spec invoke.Spec) (*hostmod.Registry, error) {
	reg := hostmod.New()
	if err := secret.Register(reg, spec, r.secrets); err != nil {
		return nil, err
	}
	return reg, nil
}

// served is every kind a host module here answers.
var served = map[string]bool{specs.KindSecret: true}

// unserved says which of the workload's grants have no host module yet.
func (r *Runtime) unserved(spec invoke.Spec) {
	kinds := map[string]bool{}
	for _, g := range spec.Reaches {
		if g.Kind != invoke.MountKind && !served[g.Kind] {
			kinds[g.Kind] = true
		}
	}
	if len(kinds) == 0 {
		return
	}
	names := make([]string, 0, len(kinds))
	for kind := range kinds {
		names = append(names, kind)
	}
	sort.Strings(names)
	r.say("warp: %s declares access this tier has no host module for yet (%s)",
		spec.Name, strings.Join(names, ", "))
}

// timeoutOf is the spec's own bound, or the pool's default when it states none.
func timeoutOf(spec invoke.Spec) time.Duration {
	if spec.Timeout > 0 {
		return spec.Timeout
	}
	return invoke.DefaultTimeout
}

// stackFor is the call-stack budget for an arena: maxStack, but never more
// than an eighth of the arena, which must leave room for the heap.
func stackFor(memory int64) int {
	return int(min(maxStack, memory/8))
}
