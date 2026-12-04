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

	"github.com/taubyte/tau/pkg/invoke"
)

// The URL a request arrives at, and what a non-HTTP invocation arrives as, as in
// the wasm tier. The host is a placeholder: the gateway already matched the name.
const (
	origin        = "http://workload.invalid"
	defaultMethod = "POST"
)

// instance is one realm, serving one request at a time.
type instance struct {
	slot
	rt *engine.Runtime

	// serve is the handler, bound by the prelude; answer and settleWork are the
	// request's answer and its waitUntil work; guard races a promise against
	// a cancellation; reserve grows the window.
	serve      engine.Value
	answer     engine.Value
	settleWork engine.Value
	guard      engine.Value
	reserve    engine.Value

	// window is the buffer bytes cross through (see host.go), current the
	// request being served, seq its number, response what its handler
	// answered, and waits whether it handed anything to waitUntil.
	window   engine.Value
	current  *invoke.Request
	seq      int
	response *invoke.Response
	waits    bool
}

var _ invoke.Instance = (*instance)(nil)

func (r *Runtime) instantiate(ctx context.Context, spec invoke.Spec, b *bundle, export string) (*instance, error) {
	modules, err := r.modules(spec)
	if err != nil {
		return nil, fmt.Errorf("js: %s's host modules: %w", spec.Name, err)
	}
	memory := spec.Memory
	if memory <= 0 {
		memory = DefaultMemory
	}
	rt, err := newRealm(append(r.mode.options(), engine.WithMemoryLimit(int(memory)), engine.WithStackLimit(stackFor(memory)))...)
	if err != nil {
		return nil, fmt.Errorf("%w: %s, with %d bytes: %w", ErrEngine, spec.Name, memory, err)
	}

	i := &instance{slot: newSlot(spec), rt: rt}
	i.engine = rt

	var stdout, stderr io.Writer
	if r.output != nil {
		stdout, stderr = r.output(spec)
	}

	deadline := i.deadlineOf(ctx)
	a := i.arm(deadline)
	run, stop := i.bound(ctx, deadline)
	err = facade(func() error {
		return rt.RunContext(run, func() error { return i.boot(r, b, modules, export, stdout, stderr, run, deadline) })
	})
	stop()
	if a.disarm() && err == nil {
		err = engine.ErrTimeout
	}
	if err != nil {
		i.end()
		rt.Close()
		return nil, i.fault(err)
	}
	return i, nil
}

func newRealm(opts ...engine.Option) (rt *engine.Runtime, err error) {
	err = facade(func() error {
		rt, err = engine.New(opts...)
		return err
	})
	return rt, err
}

// glueFunc is one function the prelude hands back, and where the instance keeps it.
type glueFunc struct {
	name string
	into *engine.Value
}

// boot runs the prelude, evaluates the entry and binds its handler.
func (i *instance) boot(r *Runtime, b *bundle, modules *hostmod.Registry, export string, stdout, stderr io.Writer, ctx context.Context, deadline time.Time) error {
	install, err := i.rt.RunProgram(r.prelude)
	if err != nil {
		return fmt.Errorf("js: running the prelude: %w", err)
	}
	host, err := i.hostObject(stdout, stderr)
	if err != nil {
		return err
	}
	glue, err := i.rt.Call(install, engine.Value{}, host)
	if err != nil {
		return fmt.Errorf("js: running the prelude: %w", err)
	}
	for _, f := range []glueFunc{{"answer", &i.answer}, {"settle", &i.settleWork}, {"guard", &i.guard}, {"reserve", &i.reserve}} {
		if *f.into, err = glue.Get(f.name); err != nil {
			return fmt.Errorf("js: running the prelude: %w", err)
		}
	}
	if r.realm != nil {
		if err := r.realm(i.rt); err != nil {
			return err
		}
	}

	if err := i.rt.SetHostModules(modules); err != nil {
		return fmt.Errorf("js: %s's host modules: %w", i.name, err)
	}
	i.rt.SetModuleHost(b.host())
	imported, err := i.rt.ImportModule("", b.entry, nil)
	if err != nil {
		return err
	}
	ns, err := i.wait(ctx, imported, deadline)
	if err != nil {
		if b.broken != nil {
			err = b.broken
		}
		return fmt.Errorf("evaluating %s: %w", b.entry, err)
	}

	bind, err := glue.Get("bind")
	if err != nil {
		return fmt.Errorf("js: running the prelude: %w", err)
	}
	name, err := i.rt.ToValue(export)
	if err != nil {
		return err
	}
	bound, err := i.rt.Call(bind, engine.Value{}, ns, name)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoHandler, b.entry, err)
	}
	if bound.IsString() {
		return fmt.Errorf("%w: %s: %s", ErrNoHandler, b.entry, bound.String())
	}
	i.serve = bound
	return nil
}

// Serve hands one request to the handler. It answers when the handler's
// response settles; what the handler gave ctx.waitUntil keeps the instance
// checked out after that, until it settles or the deadline hits.
func (i *instance) Serve(ctx context.Context, req *invoke.Request) (*invoke.Response, error) {
	if err := i.enter(ctx); err != nil {
		return nil, err
	}
	deadline := i.deadlineOf(ctx)
	a := i.arm(deadline)

	resp, waiting, err := i.handle(ctx, req, deadline)
	pending := false
	if err == nil {
		pending, err = i.pending(waiting)
	}
	if err != nil || !pending {
		if err := i.leave(err, a); err != nil {
			return nil, err
		}
		return resp, nil
	}

	if done, ok := invoke.Linger(ctx); ok {
		go func() { done(i.settle(ctx, waiting, deadline, a) != nil) }()
		return resp, nil
	}
	// Driven directly, there is no slot to keep checked out, so the work
	// finishes before the answer goes back.
	if err := i.settle(ctx, waiting, deadline, a); err != nil {
		return nil, err
	}
	return resp, nil
}

func (i *instance) handle(ctx context.Context, req *invoke.Request, deadline time.Time) (resp *invoke.Response, waiting engine.Value, err error) {
	if req == nil {
		req = &invoke.Request{}
	}
	i.current, i.response, i.waits = req, nil, false
	i.seq++
	defer func() { i.current, i.response = nil, nil }()

	run, stop := i.bound(ctx, deadline)
	defer stop()
	err = facade(func() error {
		return i.rt.RunContext(run, func() error {
			// The body goes into the window before the handler runs, and
			// failing to make room for it is the arena refusing it.
			if err := i.fit(req.Body); err != nil {
				return fmt.Errorf("%w: the request does not fit: %w", ErrOutOfMemory, err)
			}
			// The answer reaches Go through respond; only then is the promise fetched, since
			// every Value Go holds is pinned until Go collects.
			if _, err := i.rt.Call(i.serve, engine.Value{}); err != nil {
				return err
			}
			if i.response == nil {
				answer, err := i.rt.Call(i.answer, engine.Value{})
				if err != nil {
					return err
				}
				if _, err := i.wait(run, answer, deadline); err != nil {
					return err
				}
			}
			if resp = i.response; resp == nil {
				return errors.New("js: the prelude answered nothing")
			}
			if i.waits {
				waiting, err = i.rt.Call(i.settleWork, engine.Value{})
			}
			return err
		})
	})
	return resp, waiting, err
}

// settle waits for the waitUntil work a request left. It outlives the caller
// but not the deadline, and not Close.
func (i *instance) settle(ctx context.Context, waiting engine.Value, deadline time.Time, a *alarm) error {
	run, stop := i.bound(context.WithoutCancel(ctx), deadline)
	defer stop()
	err := facade(func() error {
		return i.rt.RunContext(run, func() error {
			_, err := i.wait(run, waiting, deadline)
			return err
		})
	})
	return i.leave(err, a)
}

// pairs is headers as the flat name/value list the prelude reads, names
// lower-cased and sorted so one request always reads the same way.
func pairs(headers map[string][]string) []string {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	flat := make([]string, 0, 2*len(names))
	for _, name := range names {
		for _, value := range headers[name] {
			flat = append(flat, strings.ToLower(name), value)
		}
	}
	return flat
}

// wait runs posted work and promise jobs until p settles, the deadline passes
// or ctx ends.
func (i *instance) wait(ctx context.Context, p engine.Value, deadline time.Time) (engine.Value, error) {
	state, result, ok, err := i.rt.PromiseState(p)
	if err != nil {
		return engine.Value{}, err
	}
	if !ok {
		return p, nil
	}
	if state == engine.PromiseFulfilled {
		return result, nil
	}

	// Await ends only when its promise settles, so a cancellation has to
	// settle one: p is raced against a rejection posted when ctx ends.
	guarded, err := i.rt.Call(i.guard, engine.Value{}, p)
	if err != nil {
		return engine.Value{}, err
	}
	cancel, err := guarded.Get("1")
	if err != nil {
		return engine.Value{}, err
	}
	race, err := guarded.Get("0")
	if err != nil {
		return engine.Value{}, err
	}
	stop := context.AfterFunc(ctx, func() {
		i.rt.Post(func() {
			// Outside ctx, which is over and would interrupt the very call
			// that ends the wait. If it cannot run, the wait still ends at its
			// deadline.
			i.rt.RunContext(context.Background(), func() error {
				_, err := cancel.Call(engine.Value{})
				return err
			})
		})
	})
	defer stop()

	v, err := i.rt.Await(race, deadline)
	if err != nil && ctx.Err() != nil {
		return engine.Value{}, ctx.Err()
	}
	return v, err
}

func (i *instance) pending(v engine.Value) (bool, error) {
	state, _, ok, err := i.rt.PromiseState(v)
	return ok && state == engine.PromisePending, err
}

// leave gives the gate back, retiring the instance when the call failed or its
// alarm went off.
func (i *instance) leave(err error, a *alarm) error {
	if a.disarm() && err == nil {
		err = engine.ErrTimeout
	}
	if err != nil {
		err = i.fault(err)
	}
	return i.release(err)
}

// fault names what ended a call.
func (i *instance) fault(err error) error {
	switch {
	case errors.Is(err, ErrOutOfMemory):
		return fmt.Errorf("%s: %w", i.name, err)
	case errors.Is(err, engine.ErrOutOfMemory):
		return fmt.Errorf("%w: %s: %w", ErrOutOfMemory, i.name, err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("js: %s: %w", i.name, err)
	case errors.Is(err, engine.ErrTimeout), errors.Is(err, engine.ErrInterrupted), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %s: %w", ErrDeadline, i.name, err)
	}
	return fmt.Errorf("%s: %w", i.name, err)
}

// Close ends whatever is running, waits for it, and closes the realm. It is
// safe to call more than once.
func (i *instance) Close() error {
	if i.shut() {
		i.rt.Close()
	}
	return nil
}
