package artifact_test

import (
	"archive/zip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/containers"
	"github.com/taubyte/tau/pkg/containers/core"
	"github.com/taubyte/tau/services/builder/artifact"
)

// hostBackend is a core.Backend running the container's command as a host process
// in its volume's source, exercising Make without a daemon.
type hostBackend struct {
	held      bool
	pullErr   error
	createErr error

	config  *core.ContainerConfig
	exit    int
	logs    *io.PipeReader
	exited  chan struct{}
	removed bool
}

type hostImage struct {
	core.Image
	backend *hostBackend
}

func (i hostImage) Pull(context.Context) error  { return i.backend.pullErr }
func (i hostImage) Exists(context.Context) bool { return i.backend.held }

func (b *hostBackend) BackendType() core.BackendType                { return core.BackendTypeDocker }
func (b *hostBackend) Image(string) core.Image                      { return hostImage{backend: b} }
func (b *hostBackend) HealthCheck(context.Context) error            { return nil }
func (b *hostBackend) Capabilities() core.BackendCapabilities       { return core.BackendCapabilities{} }
func (b *hostBackend) Stop(context.Context, core.ContainerID) error { return nil }
func (b *hostBackend) Wait(ctx context.Context, _ core.ContainerID) error {
	select {
	case <-b.exited:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (b *hostBackend) Clean(context.Context, time.Duration, string, ...string) error {
	return nil
}

func (b *hostBackend) Create(_ context.Context, config *core.ContainerConfig) (core.ContainerID, error) {
	if b.createErr != nil {
		return "", b.createErr
	}
	b.config = config
	return "host", nil
}

func (b *hostBackend) Start(ctx context.Context, _ core.ContainerID) error {
	var dir string
	for _, v := range b.config.Volumes {
		if rel, ok := strings.CutPrefix(b.config.WorkDir, v.Destination); ok && (rel == "" || rel[0] == '/') {
			dir = filepath.Join(v.Source, rel)
		}
	}
	if dir == "" {
		return errors.New("the working directory is not a mount")
	}

	// The process runs on its own and its output is framed into a pipe as it
	// is written, the way a runtime's followed log arrives.
	cmd := exec.CommandContext(context.WithoutCancel(ctx), b.config.Command[0], b.config.Command[1:]...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, b.config.Env...)
	reader, writer := io.Pipe()
	var mu sync.Mutex
	cmd.Stdout = &framer{mu: &mu, w: writer, stream: 1}
	cmd.Stderr = &framer{mu: &mu, w: writer, stream: 2}
	if err := cmd.Start(); err != nil {
		return err
	}
	b.logs, b.exited = reader, make(chan struct{})
	go func() {
		var exit *exec.ExitError
		if errors.As(cmd.Wait(), &exit) {
			b.exit = exit.ExitCode()
		}
		writer.Close()
		close(b.exited)
	}()
	return nil
}

type framer struct {
	mu     *sync.Mutex
	w      io.Writer
	stream byte
}

func (f *framer) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var header [8]byte
	header[0] = f.stream
	binary.BigEndian.PutUint32(header[4:], uint32(len(p)))
	if _, err := f.w.Write(header[:]); err != nil {
		return 0, err
	}
	return f.w.Write(p)
}

func (b *hostBackend) Logs(context.Context, core.ContainerID) (io.ReadCloser, error) {
	return b.logs, nil
}

func (b *hostBackend) Inspect(context.Context, core.ContainerID) (*core.ContainerInfo, error) {
	return &core.ContainerInfo{ID: "host", ExitCode: b.exit, Status: "exited"}, nil
}

func (b *hostBackend) Remove(context.Context, core.ContainerID) error {
	b.removed = true
	return nil
}

func runBuild(t *testing.T, backend *hostBackend, spec artifact.Spec, opts ...artifact.EngineOption) (string, string, error) {
	t.Helper()
	e, err := artifact.NewEngine(backend, opts...)
	require.NoError(t, err)

	var log strings.Builder
	product, err := e.Make(t.Context(), spec, &log)
	if err != nil {
		return "", log.String(), err
	}
	defer product.Close()
	body, err := io.ReadAll(product)
	require.NoError(t, err)
	return string(body), log.String(), nil
}

func TestMakeRunsTheBuildConfined(t *testing.T) {
	backend := &hostBackend{}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "input"), []byte("hello"), 0o644))

	body, log, err := runBuild(t, backend, artifact.Spec{
		Dir:       dir,
		Steps:     []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"echo building", "echo warned >&2", "mkdir -p out", "cp input out/app.wasm"}}},
		Variables: map[string]string{"GREETING": "hi"},
		Output:    "out/app.wasm",
	})
	require.NoError(t, err)
	require.Equal(t, "hello", body)
	require.Contains(t, log, "building")
	require.Contains(t, log, "warned", "stderr is part of the job's log")

	c := backend.config
	require.Equal(t, "busybox:1.36", c.Image)
	require.Equal(t, "/src", c.WorkDir)
	require.Equal(t, []core.VolumeMount{{Source: dir, Destination: "/src"}}, c.Volumes)
	require.NotNil(t, c.Network)
	require.True(t, c.Network.RestrictEgress, "a build always runs with egress restricted")
	require.Contains(t, c.Env, "GREETING=hi")
	require.True(t, backend.removed)
}

func TestMakePacksAJSFunctionsBundle(t *testing.T) {
	body, _, err := runBuild(t, &hostBackend{}, artifact.Spec{
		Dir:      t.TempDir(),
		Steps:    []artifact.Step{{Name: "build", Image: "node:22", Commands: []string{"mkdir -p dist", "echo 'export default {}' > dist/worker.js"}}},
		Output:   "dist",
		Type:     "warp",
		Language: "javascript",
		Entry:    "worker.js",
	})
	require.NoError(t, err)

	z, err := zip.NewReader(strings.NewReader(body), int64(len(body)))
	require.NoError(t, err)
	var names []string
	for _, f := range z.File {
		names = append(names, f.Name)
	}
	require.ElementsMatch(t, []string{"manifest.json", "worker.js"}, names)
}

func TestMakeStopsAtTheFirstFailingCommand(t *testing.T) {
	dir := t.TempDir()
	_, _, err := runBuild(t, &hostBackend{}, artifact.Spec{
		Dir:    dir,
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"false", "echo ran > out"}}},
		Output: "out",
	})
	require.ErrorIs(t, err, containers.ErrorExitCode)
	require.NoFileExists(t, filepath.Join(dir, "out"))
}

func TestMakeLogsTheOutputOfAFailingBuild(t *testing.T) {
	_, log, err := runBuild(t, &hostBackend{}, artifact.Spec{
		Dir:    t.TempDir(),
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"echo compiling", "echo main.go:3: undefined: x >&2", "false"}}},
		Output: "out",
	})
	require.ErrorIs(t, err, containers.ErrorExitCode)
	require.Contains(t, log, "compiling")
	require.Contains(t, log, "main.go:3: undefined: x")
}

// signal reports when the log first contains want.
type signal struct {
	mu   sync.Mutex
	buf  strings.Builder
	want string
	seen chan struct{}
}

func (s *signal) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	had := strings.Contains(s.buf.String(), s.want)
	s.buf.Write(p)
	if !had && strings.Contains(s.buf.String(), s.want) {
		close(s.seen)
	}
	return len(p), nil
}

func TestMakeLogsTheBuildWhileItRuns(t *testing.T) {
	dir := t.TempDir()
	e, err := artifact.NewEngine(&hostBackend{})
	require.NoError(t, err)

	log := &signal{want: "compiling", seen: make(chan struct{})}
	done := make(chan error, 1)
	go func() {
		product, err := e.Make(t.Context(), artifact.Spec{
			Dir:    dir,
			Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"echo compiling", "while [ ! -f release ]; do sleep 0.02; done", "echo linked", "printf built > out"}}},
			Output: "out",
		}, log)
		if err == nil {
			product.Close()
		}
		done <- err
	}()

	select {
	case <-log.seen:
	case err := <-done:
		t.Fatalf("the build ended before its first line was logged: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first line must reach the log while the build is still running")
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "release"), nil, 0o644))
	require.NoError(t, <-done)
	require.Contains(t, log.buf.String(), "linked")
}

type brokenLog struct{}

func (brokenLog) Write([]byte) (int, error) { return 0, errors.New("log full") }

func TestMakeSurvivesALogThatStopsTakingBytes(t *testing.T) {
	e, err := artifact.NewEngine(&hostBackend{})
	require.NoError(t, err)

	product, err := e.Make(t.Context(), artifact.Spec{
		Dir:    t.TempDir(),
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"echo noisy", "printf built > out"}}},
		Output: "out",
	}, brokenLog{})
	require.NoError(t, err, "a log that fails says nothing about the build")
	body, err := io.ReadAll(product)
	product.Close()
	require.NoError(t, err)
	require.Equal(t, "built", string(body))
}

func TestMakeWithNoVariablesSetsNoEnvironment(t *testing.T) {
	backend := &hostBackend{}
	body, _, err := runBuild(t, backend, artifact.Spec{
		Dir:    t.TempDir(),
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"printf built > out"}}},
		Output: "out",
	})
	require.NoError(t, err)
	require.Equal(t, "built", body)
	require.Empty(t, backend.config.Env)
}

func TestMakeReportsAMissingProduct(t *testing.T) {
	_, _, err := runBuild(t, &hostBackend{}, artifact.Spec{
		Dir:    t.TempDir(),
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"true"}}},
		Output: "target/app.wasm",
	})
	require.ErrorContains(t, err, "left nothing at")
}

func TestMakeFailsWhenTheImageCannotBePulled(t *testing.T) {
	_, _, err := runBuild(t, &hostBackend{pullErr: errors.New("registry down")}, artifact.Spec{
		Dir: t.TempDir(), Steps: []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"true"}}}, Output: "out",
	})
	require.ErrorContains(t, err, "registry down")
}

func TestMakeFailsWhenTheContainerCannotBeCreated(t *testing.T) {
	_, _, err := runBuild(t, &hostBackend{createErr: errors.New("no egress firewall")}, artifact.Spec{
		Dir: t.TempDir(), Steps: []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"true"}}}, Output: "out",
	})
	require.ErrorContains(t, err, "no egress firewall")
}

func TestMakeRunsInTheResourcesDirectoryOfTheWholeCheckout(t *testing.T) {
	backend := &hostBackend{}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "services", "hello"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "wit"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "wit", "world.wit"), []byte("shared"), 0o644))

	body, _, err := runBuild(t, backend, artifact.Spec{
		Dir:    dir,
		Path:   "services/hello",
		Steps:  []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"mkdir -p out", "cp ../../wit/world.wit out/app.wasm"}}},
		Output: "out/app.wasm",
	})
	require.NoError(t, err)
	require.Equal(t, "shared", body)
	require.Equal(t, "/src/services/hello", backend.config.WorkDir)
	require.Equal(t, []core.VolumeMount{{Source: dir, Destination: "/src"}}, backend.config.Volumes)
}

func TestMakeKeepsAClimbingPathInsideTheCheckout(t *testing.T) {
	backend := &hostBackend{}
	_, _, err := runBuild(t, backend, artifact.Spec{
		Dir: t.TempDir(), Path: "../../etc", Steps: []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"printf x > out"}}}, Output: "out",
	})
	require.NoError(t, err)
	require.Equal(t, "/src", backend.config.WorkDir)
}

func TestMakeHandsEveryStepItsVariables(t *testing.T) {
	backend := &hostBackend{}
	body, _, err := runBuild(t, backend, artifact.Spec{
		Dir: t.TempDir(),
		Steps: []artifact.Step{
			{Name: "first", Image: "busybox:1.36", Commands: []string{"printf %s \"$GREETING\" > half"}},
			{Name: "second", Image: "busybox:1.36", Commands: []string{"printf %s-%s \"$(cat half)\" \"$GREETING\" > out"}},
		},
		Variables: map[string]string{"GREETING": "hi"},
		Output:    "out",
	})
	require.NoError(t, err)
	require.Equal(t, "hi-hi", body, "the second step read what the first left, with the same values")
}

func TestAFailingStepEndsTheBuild(t *testing.T) {
	dir := t.TempDir()
	_, _, err := runBuild(t, &hostBackend{}, artifact.Spec{
		Dir: dir,
		Steps: []artifact.Step{
			{Name: "first", Image: "busybox:1.36", Commands: []string{"false"}},
			{Name: "second", Image: "busybox:1.36", Commands: []string{"echo ran > out"}},
		},
		Output: "out",
	})
	require.ErrorIs(t, err, containers.ErrorExitCode)
	require.ErrorContains(t, err, "step first")
	require.NoFileExists(t, filepath.Join(dir, "out"), "the step after a failing one never ran")
}

func TestMakeWithOpenEgressInstallsNoRestriction(t *testing.T) {
	backend := &hostBackend{}
	_, _, err := runBuild(t, backend, artifact.Spec{
		Dir: t.TempDir(), Steps: []artifact.Step{{Name: "build", Image: "busybox:1.36", Commands: []string{"printf x > out"}}}, Output: "out",
	}, artifact.OpenEgress())
	require.NoError(t, err)
	require.False(t, backend.config.Network != nil && backend.config.Network.RestrictEgress)
}

func TestMakeUsesAHeldImageWhenThePullFails(t *testing.T) {
	body, _, err := runBuild(t, &hostBackend{held: true, pullErr: errors.New("not in any registry")}, artifact.Spec{
		Dir: t.TempDir(), Steps: []artifact.Step{{Name: "build", Image: "tau-local/toolchain:1", Commands: []string{"printf built > out"}}}, Output: "out",
	})
	require.NoError(t, err)
	require.Equal(t, "built", body)
}

func TestARecipesDigest(t *testing.T) {
	base := artifact.Spec{
		Dir: "/one/machine", Path: "services/hello",
		Steps:     []artifact.Step{{Name: "build", Image: "rust:1.90", Commands: []string{"cargo build"}}},
		Variables: map[string]string{"A": "1"}, Output: "out.wasm",
	}
	same := base
	same.Dir = "/another/machine"
	require.Equal(t, base.Digest(), same.Digest(), "where the checkout is is not the recipe")
	require.Len(t, base.Digest(), 64)

	for name, change := range map[string]func(*artifact.Spec){
		"image": func(s *artifact.Spec) {
			s.Steps = []artifact.Step{{Name: "build", Image: "rust:1.91", Commands: []string{"cargo build"}}}
		},
		"path": func(s *artifact.Spec) { s.Path = "services/other" },
		"commands": func(s *artifact.Spec) {
			s.Steps = []artifact.Step{{Name: "build", Image: "rust:1.90", Commands: []string{"cargo build --release"}}}
		},
		"step": func(s *artifact.Spec) {
			s.Steps = append(append([]artifact.Step{}, s.Steps...), artifact.Step{Name: "shrink", Image: "binaryen", Commands: []string{"wasm-opt"}})
		},
		"variable": func(s *artifact.Spec) { s.Variables = map[string]string{"A": "2"} },
		"output":   func(s *artifact.Spec) { s.Output = "other.wasm" },
		"type":     func(s *artifact.Spec) { s.Type = "warp" },
		"language": func(s *artifact.Spec) { s.Language = "python" },
		"entry":    func(s *artifact.Spec) { s.Entry = "main.py" },
	} {
		changed := base
		change(&changed)
		require.NotEqual(t, base.Digest(), changed.Digest(), "a different %s is a different recipe", name)
	}
}
