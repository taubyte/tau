package warp_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/samyfodil/warp/python"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/warp"
	"github.com/taubyte/tau/pkg/invoke/warp/archive"
)

// packPython is an archive whose entry is main.py.
func packPython(t testing.TB, files map[string]string) []byte {
	t.Helper()
	raw := map[string][]byte{}
	for name, src := range files {
		raw[name] = []byte(src)
	}
	var buf bytes.Buffer
	require.NoError(t, archive.Write(&buf, archive.Python, "main.py", raw))
	return buf.Bytes()
}

// newPython is a fixture whose archive's entry is main.py.
func newPython(t testing.TB, files map[string]string, secrets reader, opts ...warp.Option) *fixture {
	t.Helper()
	f := newFixtureReading(t, map[string]string{"worker.js": hello}, secrets, opts...)
	f.store.put("asset", packPython(t, files))
	// A start runs its program against the call's own bound.
	f.spec.Timeout = patient(invoke.DefaultTimeout)
	return f
}

// patient is d as long as the interpreter needs it to be in this build.
func patient(d time.Duration) time.Duration { return d * slowdown }

const echoPy = `from tau import Response

def on_fetch(request):
    return Response(f"{request.method} {request.url} {request.headers.get('x-tag')}", status=201, headers={"x-seen": "yes"})
`

func TestThePythonFixtureAnswersTheMethodAndTheBody(t *testing.T) {
	files := map[string][]byte{}
	for _, name := range []string{"src/main.py", "src/answer.py"} {
		body, err := os.ReadFile(filepath.Join("fixtures", "answer_py", filepath.FromSlash(name)))
		require.NoError(t, err)
		files[name] = body
	}
	var packed bytes.Buffer
	require.NoError(t, archive.Write(&packed, archive.Python, "src/main.py", files))

	assets := &store{}
	assets.put("answer", packed.Bytes())
	tier, err := warp.New(assets, reader{})
	require.NoError(t, err)
	instance, err := tier.Start(context.Background(), invoke.Spec{Runtime: warp.Name, Name: "shop/prod/function/answer", Artifact: "answer"})
	require.NoError(t, err)
	t.Cleanup(func() { instance.Close() })

	posted := serve(t, instance, &invoke.Request{Method: "POST", Path: "/", Body: []byte("ping")})
	require.Equal(t, 200, posted.Status)
	require.Equal(t, "POST ping", string(posted.Body))
	require.Equal(t, []string{"text/plain;charset=UTF-8"}, posted.Headers["Content-Type"])
	require.Equal(t, "GET ", string(serve(t, instance, get("/orders")).Body), "module state outlives a request")
}

func TestAPythonHandlerSeesTheRequestAndSetsTheResponse(t *testing.T) {
	inst := newPython(t, map[string]string{"main.py": echoPy}, reader{}).start()
	resp := serve(t, inst, &invoke.Request{Path: "orders?x=1", Headers: map[string][]string{"X-Tag": {"blue"}}})
	require.Equal(t, 201, resp.Status)
	require.Equal(t, "POST http://workload.invalid/orders?x=1 blue", string(resp.Body))
	require.Equal(t, []string{"yes"}, resp.Headers["X-Seen"])
}

func TestAPythonHandlerAnswersBytesAndJSON(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `from tau import Response

async def on_fetch(request):
    data = await request.json()
    if data["as"] == "bytes":
        return Response(await request.bytes())
    return Response.json({"got": data["as"]}, status=202)
`}, reader{})
	inst := f.start()

	raw := serve(t, inst, &invoke.Request{Body: []byte(`{"as": "bytes"}`)})
	require.Equal(t, `{"as": "bytes"}`, string(raw.Body))
	require.Empty(t, raw.Headers["Content-Type"])

	asJSON := serve(t, inst, &invoke.Request{Body: []byte(`{"as": "json"}`)})
	require.Equal(t, 202, asJSON.Status)
	require.JSONEq(t, `{"got": "json"}`, string(asJSON.Body))
	require.Equal(t, []string{"application/json"}, asJSON.Headers["Content-Type"])
}

func TestExecutionCallNamesThePythonHandler(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": echoPy + `
def other(request):
    return Response("other")
`}, reader{})
	f.spec.Settings = map[string]string{warp.SettingCall: "other"}
	require.Equal(t, "other", string(serve(t, f.start(), get("/")).Body))
}

func TestAPythonEntryWithoutItsHandlerIsRefused(t *testing.T) {
	for name, src := range map[string]string{
		"none":        "x = 1\n",
		"not a call":  "on_fetch = 3\n",
		"a bad entry": "def on_fetch(:\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newPython(t, map[string]string{"main.py": src}, reader{})
			_, err := f.tier.Start(t.Context(), f.spec)
			require.Error(t, err)
			if name != "a bad entry" {
				require.ErrorIs(t, err, warp.ErrNoHandler)
			}
		})
	}
}

func TestAPythonHandlerThatFailsRetiresItsInstance(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `def on_fetch(request):
    raise ValueError("no such order")
`}, reader{})
	inst := f.start()
	_, err := inst.Serve(t.Context(), get("/"))
	require.ErrorContains(t, err, "ValueError: no such order")
	require.Contains(t, f.logs.err(), "Traceback", "the author reads the traceback in the function's log")

	_, err = inst.Serve(t.Context(), get("/"))
	require.ErrorIs(t, err, invoke.ErrNotServable)
}

func TestAPythonHandlerMustAnswerAResponse(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": "def on_fetch(request):\n    return 'a str'\n"}, reader{})
	_, err := f.start().Serve(t.Context(), get("/"))
	require.ErrorContains(t, err, "not a Response")
}

func TestAPythonHandlerThatNeedsAnEventLoopIsRefused(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `import asyncio
from tau import Response

async def on_fetch(request):
    await asyncio.get_event_loop().create_future()
    return Response("never")
`}, reader{})
	_, err := f.start().Serve(t.Context(), get("/"))
	require.Error(t, err)
}

func TestPrintGoesToTheFunctionsLog(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `import sys
from tau import Response

def on_fetch(request):
    print("served", request.method)
    print("warned", file=sys.stderr)
    return Response("ok")
`}, reader{})
	serve(t, f.start(), get("/"))
	require.Contains(t, f.logs.out(), "served GET")
	require.Contains(t, f.logs.err(), "warned")
}

func TestAPythonProgramReachesNothingOfTheHost(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `import os
from tau import Response

def tried(do):
    try:
        do()
        return "yes"
    except OSError:
        return "no"

def write():
    with open("/app/main.py", "w") as out:
        out.write("x")

def on_fetch(request):
    seen = [
        tried(lambda: open("/etc/hostname").read()),
        tried(write),
        str(len(os.environ)),
        open("/app/main.py").read()[:4],
    ]
    return Response(" ".join(seen))
`}, reader{})
	require.Equal(t, "no no 0 impo", string(serve(t, f.start(), get("/")).Body))
}

func TestAPythonCallPastItsDeadlineRetiresTheInstance(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": "def on_fetch(request):\n    while True:\n        pass\n"}, reader{})
	f.spec.Timeout = patient(time.Second)
	inst := f.start()
	_, err := inst.Serve(t.Context(), get("/"))
	require.ErrorIs(t, err, warp.ErrDeadline)
	_, err = inst.Serve(t.Context(), get("/"))
	require.ErrorIs(t, err, invoke.ErrNotServable)
}

func TestAPythonEntryThatLoopsIsStoppedAtItsDeadline(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": "while True:\n    pass\n"}, reader{})
	f.spec.Timeout = 200 * time.Millisecond
	_, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrDeadline)
}

func TestAPythonCallTheCallerAbandonsEnds(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": "def on_fetch(request):\n    while True:\n        pass\n"}, reader{})
	inst := f.start()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := inst.Serve(ctx, get("/"))
	require.Error(t, err)
}

func TestAPythonProgramPastItsMemoryRetiresTheInstance(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `held = []

def on_fetch(request):
    while True:
        held.append(bytearray(1 << 20))
`}, reader{})
	f.spec.Memory = 32 << 20
	_, err := f.start().Serve(t.Context(), get("/"))
	require.ErrorIs(t, err, warp.ErrOutOfMemory)
}

func TestAClosedPythonInstanceServesNothing(t *testing.T) {
	inst := newPython(t, map[string]string{"main.py": echoPy}, reader{}).start()
	require.NoError(t, inst.Close())
	require.NoError(t, inst.Close())
	_, err := inst.Serve(t.Context(), get("/"))
	require.ErrorIs(t, err, invoke.ErrNotServable)
}

func TestAPythonEntryRunsFromItsCompiledForm(t *testing.T) {
	prog, err := python.Compile("main.py", `from tau import Response

def on_fetch(request):
    return Response("compiled")
`)
	require.NoError(t, err)
	unit, err := prog.Marshal()
	require.NoError(t, err)

	f := newPython(t, map[string]string{"main.py": echoPy}, reader{})
	var buf bytes.Buffer
	require.NoError(t, archive.Write(&buf, archive.Python, "main.py", map[string][]byte{"main.py": []byte(echoPy), "main.py.wpy": unit}))
	f.store.put("asset", buf.Bytes())
	require.Equal(t, "compiled", string(serve(t, f.start(), get("/")).Body))

	buf.Reset()
	require.NoError(t, archive.Write(&buf, archive.Python, "main.py", map[string][]byte{"main.py": []byte(echoPy), "main.py.wpy": []byte("not bytecode")}))
	f.store.put("asset", buf.Bytes())
	_, err = f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrCompiled)
}

func TestAPythonFunctionReadsItsSecretThroughTheVaultModule(t *testing.T) {
	f := newPython(t, map[string]string{"main.py": `from tau import Response
from wit_world.imports import vault

def on_fetch(request):
    label = request.url.rsplit("/", 1)[1]
    try:
        return Response(vault.get(label))
    except Exception as e:
        return Response(type(e).__name__, status=403)
`}, reader{"h1": "sk_live_1"})
	f.spec.Reaches = []invoke.Grant{
		{Kind: "secret", Label: "stripe", Handle: "h1", Ops: []string{"get"}},
		{Kind: "secret", Label: "unset", Handle: "h2", Ops: []string{"get"}},
	}
	inst := f.start()
	require.Equal(t, "sk_live_1", string(serve(t, inst, get("/stripe")).Body))
	refused := serve(t, inst, get("/unset"))
	require.Equal(t, 403, refused.Status)
}
