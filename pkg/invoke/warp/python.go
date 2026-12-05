package warp

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"

	"github.com/samyfodil/warp/hostos"
	"github.com/samyfodil/warp/js"
	"github.com/samyfodil/warp/python"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/warp/archive"
)

// Where a Python program finds its code: the archive at appDir, imported from
// the entry's own directory as `python <entry>` would, and the tau module at
// preludeDir, ahead of it so an archive cannot shadow it.
const (
	appDir     = "/app"
	preludeDir = "/tau"
)

//go:embed python/tau.py
var preludePython embed.FS

// pyInstance is one interpreter, serving one request at a time.
type pyInstance struct {
	slot
	rt     *python.Runtime
	stderr io.Writer

	// serve is the dispatcher tau._bind made around the handler.
	serve python.Value
}

var _ invoke.Instance = (*pyInstance)(nil)

// startPython starts an interpreter over b, runs its entry module and binds
// function as the handler.
func (r *Runtime) startPython(ctx context.Context, spec invoke.Spec, b *bundle, function string) (*pyInstance, error) {
	modules, err := r.modules(spec)
	if err != nil {
		return nil, fmt.Errorf("warp: %s's host modules: %w", spec.Name, err)
	}
	memory := spec.Memory
	if memory <= 0 {
		memory = DefaultMemory
	}
	stdout, stderr := io.Discard, io.Discard
	if r.output != nil {
		if out, errs := r.output(spec); out != nil || errs != nil {
			stdout, stderr = orDiscard(out), orDiscard(errs)
		}
	}
	prelude, err := fs.Sub(preludePython, "python")
	if err != nil {
		return nil, err
	}

	host := hostos.None()
	host.FS = hostos.Mount(hostos.Mount(host.FS, appDir, b.dir), preludeDir, prelude)
	rt, err := python.New(
		python.WithHost(host),
		python.WithConfig(python.Config{
			NoPathZero: true,
			PythonPath: []string{preludeDir, path.Join(appDir, path.Dir(b.entry))},
			Flags:      python.Flags{NoSite: 1, NoUserSite: 1, IgnoreEnvironment: 1, DontWriteBytecode: 1},
		}),
		python.WithStdio(nil, stdout, stderr),
		python.WithMemoryLimit(int(memory)),
		python.WithHostModules(modules),
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %s, with %d bytes: %w", ErrEngine, spec.Name, memory, err)
	}

	i := &pyInstance{slot: newSlot(spec), rt: rt, stderr: stderr}
	i.engine = rt
	deadline := i.deadlineOf(ctx)
	a := i.arm(deadline)
	run, stop := i.bound(ctx, deadline)
	interrupt := context.AfterFunc(run, rt.Interrupt)
	err = i.boot(b, function)
	interrupt()
	stop()
	if a.disarm() && err == nil {
		err = python.ErrInterrupted
	}
	if err != nil {
		i.end()
		rt.Close()
		return nil, i.fault(err)
	}
	return i, nil
}

func orDiscard(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// boot runs the entry module, compiled when its unit ships and this engine
// wrote it, and binds its handler.
func (i *pyInstance) boot(b *bundle, function string) error {
	if err := i.runEntry(b); err != nil {
		return fmt.Errorf("running %s: %w", b.entry, err)
	}
	handler, err := i.rt.Get(function)
	if err != nil {
		return fmt.Errorf("%w: %s has no %s: %w", ErrNoHandler, b.entry, function, err)
	}
	tau, err := i.rt.Import("tau")
	if err != nil {
		return fmt.Errorf("warp: the tau module: %w", err)
	}
	bind, err := tau.GetAttr("_bind")
	if err != nil {
		return fmt.Errorf("warp: the tau module: %w", err)
	}
	if i.serve, err = bind.Call(handler); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrNoHandler, b.entry, err)
	}
	return nil
}

func (i *pyInstance) runEntry(b *bundle) error {
	if unit, ok := b.files[archive.Compiled(b.lang, b.entry)]; ok {
		p, err := python.LoadProgram(unit)
		switch {
		case err == nil:
			return i.rt.RunProgram(p)
		case !errors.Is(err, python.ErrBytecodeVersion):
			return fmt.Errorf("%w: %s: %w", ErrCompiled, archive.Compiled(b.lang, b.entry), err)
		}
	}
	return i.rt.RunFile(path.Join(appDir, b.entry))
}

// Serve hands one request to the handler and answers what it returned.
func (i *pyInstance) Serve(ctx context.Context, req *invoke.Request) (*invoke.Response, error) {
	if err := i.enter(ctx); err != nil {
		return nil, err
	}
	if req == nil {
		req = &invoke.Request{}
	}
	deadline := i.deadlineOf(ctx)
	a := i.arm(deadline)
	run, stop := i.bound(ctx, deadline)
	interrupt := context.AfterFunc(run, i.rt.Interrupt)
	resp, err := i.handle(req)
	interrupt()
	stop()
	if a.disarm() && err == nil {
		err = python.ErrInterrupted
	}
	if err != nil {
		if ctx.Err() != nil && !errors.Is(err, python.ErrInterrupted) {
			err = ctx.Err()
		}
		return nil, i.release(i.fault(err))
	}
	return resp, i.release(nil)
}

func (i *pyInstance) handle(req *invoke.Request) (*invoke.Response, error) {
	method := req.Method
	if method == "" {
		method = defaultMethod
	}
	target := req.Path
	if !strings.HasPrefix(target, "/") {
		target = "/" + target
	}
	body := req.Body
	if body == nil {
		body = []byte{}
	}
	returned, err := i.serve.CallAny(method, origin+target, pairs(req.Headers), body)
	if err != nil {
		return nil, err
	}
	parts, err := returned.Iterate()
	if err != nil || len(parts) != 3 {
		return nil, fmt.Errorf("warp: the tau module answered %s", returned.String())
	}
	status, err := parts[0].Int64()
	if err != nil {
		return nil, err
	}
	items, err := parts[1].Iterate()
	if err != nil {
		return nil, err
	}
	flat := make([]string, len(items))
	for k, item := range items {
		if flat[k], err = item.Str(); err != nil {
			return nil, err
		}
	}
	resp := answer(int(status), flat)
	if resp.Body, err = parts[2].Bytes(); err != nil {
		return nil, err
	}
	return resp, nil
}

// fault names what ended a call. A Python exception's traceback goes to the
// function's stderr, where its author reads it.
func (i *pyInstance) fault(err error) error {
	var exc *python.Exception
	switch {
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("warp: %s: %w", i.name, err)
	case errors.Is(err, python.ErrInterrupted), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %s: %w", ErrDeadline, i.name, err)
	// warp's arena is one for both languages; only its js package names the error.
	case errors.Is(err, js.ErrOutOfMemory), errors.As(err, &exc) && exc.Type == "MemoryError":
		return fmt.Errorf("%w: %s: %w", ErrOutOfMemory, i.name, err)
	case errors.As(err, &exc):
		io.WriteString(i.stderr, exc.Traceback)
	}
	return fmt.Errorf("%s: %w", i.name, err)
}

// Close ends whatever is running, waits for it, and closes the interpreter. It
// is safe to call more than once.
func (i *pyInstance) Close() error {
	if !i.shut() {
		return nil
	}
	return i.rt.Close()
}
