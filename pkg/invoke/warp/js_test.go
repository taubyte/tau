package warp_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	engine "github.com/samyfodil/warp/js"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/warp"
	"github.com/taubyte/tau/pkg/invoke/warp/archive"
)

const hello = `export default { fetch(request) { return new Response("hello " + request.method); } };`

func TestBothModesServe(t *testing.T) {
	modes := []warp.Mode{warp.ModeBytecode}
	if engine.NativeSupported() {
		modes = append(modes, warp.ModeNative, warp.ModeJIT)
	}
	for _, mode := range modes {
		t.Run(string(mode), func(t *testing.T) {
			f := newFixture(t, hello, warp.WithMode(mode))
			require.Equal(t, mode, f.tier.Mode())
			require.Equal(t, "hello GET", string(serve(t, f.start(), get("/")).Body))
		})
	}
}

func TestTheDefaultModeFollowsTheArch(t *testing.T) {
	want := warp.ModeBytecode
	if engine.NativeSupported() {
		want = warp.DefaultNativeMode
	}
	require.Equal(t, want, warp.DefaultMode())
	tier, err := warp.New(&store{}, reader{})
	require.NoError(t, err)
	require.Equal(t, want, tier.Mode())
	require.Equal(t, warp.Name, tier.Name())

	// A config that names no mode is one that asks for the default.
	tier, err = warp.New(&store{}, reader{}, warp.WithMode(""))
	require.NoError(t, err)
	require.Equal(t, want, tier.Mode())
}

func TestNewRefusesWhatItCannotUse(t *testing.T) {
	_, err := warp.New(nil, reader{})
	require.ErrorIs(t, err, warp.ErrNoAssets)
	_, err = warp.New(&store{}, nil)
	require.ErrorIs(t, err, warp.ErrNoSecrets)

	_, err = warp.New(&store{}, reader{}, warp.WithMode("turbo"))
	require.ErrorIs(t, err, warp.ErrUnknownMode)

	_, err = warp.New(&store{}, reader{}, warp.WithMaxArchive(0))
	require.ErrorIs(t, err, warp.ErrNoRoom)
}

func TestStartRefusesBeforeFetchingAnything(t *testing.T) {
	f := newFixture(t, hello)
	type testCase struct {
		adjust func(*invoke.Spec)
		want   error
	}
	cases := map[string]testCase{
		"another tier's spec": {func(s *invoke.Spec) { s.Runtime = "wasm" }, invoke.ErrNoRuntime},
		"no artifact":         {func(s *invoke.Spec) { s.Artifact = "" }, warp.ErrNoArtifact},
		"another world": {func(s *invoke.Spec) {
			s.Settings = map[string]string{warp.SettingImplements: "gateway-router"}
		}, warp.ErrUnsupportedWorld},
		"a mount": {func(s *invoke.Spec) {
			s.Reaches = []invoke.Grant{{Kind: invoke.MountKind, Label: "data"}}
		}, warp.ErrNoMounts},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			spec := f.spec
			c.adjust(&spec)
			_, err := f.tier.Start(t.Context(), spec)
			require.ErrorIs(t, err, c.want)
		})
	}

	spec := f.spec
	spec.Settings = map[string]string{warp.SettingImplements: warp.WorldHandler}
	inst, err := f.tier.Start(t.Context(), spec)
	require.NoError(t, err, "the handler world, said out loud, is this tier's")
	require.NoError(t, inst.Close())
}

func TestStartSaysWhenTheAssetCannotBeHad(t *testing.T) {
	f := newFixture(t, hello)
	f.store.err = errors.New("no provider for that cid")
	_, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorContains(t, err, "no provider for that cid")
	require.ErrorContains(t, err, f.spec.Name)
}

type broken struct{}

func (broken) Read([]byte) (int, error) { return 0, errors.New("the disk went away") }
func (broken) Close() error             { return nil }

type readerStore struct{ r io.ReadCloser }

func (s readerStore) Read(context.Context, string) (io.ReadCloser, error) { return s.r, nil }

func TestStartSaysWhenTheAssetCannotBeRead(t *testing.T) {
	tier, err := warp.New(readerStore{broken{}}, reader{})
	require.NoError(t, err)
	_, err = tier.Start(t.Context(), invoke.Spec{Name: "x", Revision: "r1", Artifact: "asset"})
	require.ErrorContains(t, err, "the disk went away")
}

func TestUnservedGrantsAreSaidOutLoud(t *testing.T) {
	var said []string
	f := newFixture(t, hello, warp.WithWarn(func(format string, args ...any) {
		said = append(said, format)
		for _, a := range args {
			said = append(said, a.(string))
		}
	}))
	f.spec.Reaches = []invoke.Grant{
		{Kind: "storage", Label: "files"}, {Kind: "cache", Label: "hot"}, {Kind: "cache", Label: "cold"},
		{Kind: "secret", Label: "key", Handle: "h1", Ops: []string{"get"}},
	}
	f.start()
	require.Len(t, said, 3)
	require.Contains(t, said[0], "no host module for yet")
	require.Equal(t, []string{f.spec.Name, "cache, storage"}, said[1:])
}

func TestAnEntryWithoutAHandlerIsRefusedByName(t *testing.T) {
	type testCase struct {
		worker string
		call   string
		want   string
	}
	cases := map[string]testCase{
		"no default export":       {`export const fetch = () => new Response("x");`, "", "the entry has no default export"},
		"a default that is 42":    {`export default 42;`, "", "its default export is not an object"},
		"a default with no fetch": {`export default { handle() {} };`, "", "its default export has no fetch method"},
		"a named export missing":  {hello, "api", `the entry has no export "api"`},
		"a fetch getter that throws": {
			`export default { get fetch() { throw new Error("no fetch for you"); } };`, "", "no fetch for you",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, c.worker)
			if c.call != "" {
				f.spec.Settings = map[string]string{warp.SettingCall: c.call}
			}
			_, err := f.tier.Start(t.Context(), f.spec)
			require.ErrorIs(t, err, warp.ErrNoHandler)
			require.ErrorContains(t, err, c.want)
			require.ErrorContains(t, err, "worker.js")
		})
	}

	f := newFixture(t, `export const api = { fetch() { return new Response("named"); } };`)
	f.spec.Settings = map[string]string{warp.SettingCall: "api"}
	require.Equal(t, "named", string(serve(t, f.start(), get("/")).Body), "execution/call names the export")
}

func TestAnEntryThatDoesNotEvaluateIsRefused(t *testing.T) {
	type testCase struct{ worker, want string }
	cases := map[string]testCase{
		"a syntax error":    {`export default {`, "SyntaxError"},
		"a top-level throw": {`throw new Error("refusing to load");`, "refusing to load"},
		"an unknown import": {`import x from "./missing.js"; export default x;`, `"./missing.js"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, c.worker)
			_, err := f.tier.Start(t.Context(), f.spec)
			require.ErrorContains(t, err, "evaluating worker.js")
			require.ErrorContains(t, err, c.want)
		})
	}
}

// A loop never blocks, so its deadline cannot run on a bubble's clock: it shows only
// that an engine which never yields is stopped. The await, on the bubble's clock,
// shows the deadline is the spec's to the nanosecond and that nothing the start ran
// outlives it.
func TestAModuleThatNeverFinishesLoadingHitsTheDeadline(t *testing.T) {
	const timeout = 100 * time.Millisecond
	t.Run("a top-level loop", func(t *testing.T) {
		f := newFixture(t, `for (;;) {} export default {};`)
		f.spec.Timeout = timeout
		began := time.Now()
		inst, err := f.tier.Start(t.Context(), f.spec)
		require.ErrorIs(t, err, warp.ErrDeadline)
		require.True(t, inst == nil)
		require.GreaterOrEqual(t, time.Since(began), timeout)
	})
	t.Run("a top-level await", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newFixture(t, `await new Promise(() => {}); export default {};`)
			f.spec.Timeout = timeout
			began := time.Now()
			inst, err := f.tier.Start(t.Context(), f.spec)
			require.ErrorIs(t, err, warp.ErrDeadline)
			require.True(t, inst == nil)
			require.Equal(t, timeout, time.Since(began))
		})
	})

	f := newFixture(t, `await later(20); export default { fetch() { return new Response("awaited"); } };`)
	require.Equal(t, "awaited", string(serve(t, f.start(), get("/")).Body), "a top-level await that settles loads")
}

func TestARealmTooSmallToStartIsRefused(t *testing.T) {
	f := newFixture(t, hello)
	f.spec.Memory = 256 << 10
	inst, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrEngine)
	require.ErrorContains(t, err, "262144 bytes")
	require.True(t, inst == nil, "a failed start is a nil Instance, not a nil *instance inside one")

	f = newFixture(t, `const big = "x".repeat(1 << 20) + "y".repeat(1 << 20); export default { fetch() { return new Response(big); } };`)
	f.spec.Memory = 1 << 20
	inst, err = f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrOutOfMemory)
	require.True(t, inst == nil)
}

func TestModulesResolveInsideTheArchive(t *testing.T) {
	f := newFixtureFiles(t, map[string]string{
		"worker.js": `
import { greet } from "./lib/greet.js";
import { mark } from "/lib/mark.mjs";
export default { fetch() { return new Response(greet() + mark); } };`,
		"lib/greet.js": `import { name } from "../name.js"; export const greet = () => "hi " + name;`,
		"lib/mark.mjs": `export const mark = "!";`,
		"name.js":      `export const name = "there";`,
	})
	require.Equal(t, "hi there!", string(serve(t, f.start(), get("/")).Body))
}

func TestNothingOfTheHostReachesTheRealm(t *testing.T) {
	f := newFixtureFiles(t, map[string]string{
		"worker.js": `
const tryImport = (s) => import(s).then(() => "loaded " + s, (e) => e.constructor.name + ": " + e.message);
export default {
  async fetch() {
    const seen = [typeof process, typeof require];
    seen.push(await tryImport("node:fs"));
    seen.push(await tryImport("lodash"));
    seen.push(await tryImport("./notes.txt"));
    seen.push(await tryImport("../outside.js"));
    seen.push(await import("./data.js", { with: { type: "json" } }).then(() => "loaded", (e) => e.message));
    return new Response(seen.join("\n"));
  },
};`,
		"notes.txt": "not a module",
		"data.js":   `export default 1;`,
	})
	lines := strings.Split(string(serve(t, f.start(), get("/")).Body), "\n")
	require.Equal(t, []string{"undefined", "undefined"}, lines[:2])
	require.Contains(t, lines[2], `TypeError: `)
	require.Contains(t, lines[2], `"node:fs" is a package or a built-in`)
	require.Contains(t, lines[3], `"lodash" is a package or a built-in`)
	require.Contains(t, lines[4], `no such module in the archive: "./notes.txt"`)
	require.Contains(t, lines[5], `no such module in the archive: "../outside.js"`)
	require.Contains(t, lines[6], "imported with attributes")
}

func zipOf(t *testing.T, members map[string][]byte, method uint16) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range members {
		w, err := z.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		require.NoError(t, err)
		_, err = w.Write(body)
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	return buf.Bytes()
}

func manifest(language, entry string, format int) []byte {
	return fmt.Appendf(nil, `{"format":%d,"language":%q,"entry":%q}`, format, language, entry)
}

func TestACorruptArchiveIsRefusedByName(t *testing.T) {
	worker := []byte(hello)
	good := zipOf(t, map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "worker.js", archive.Format), "worker.js": worker}, zip.Deflate)
	flipped := bytes.Clone(good)
	flipped[bytes.Index(flipped, []byte("worker.js"))+len("worker.js")+20] ^= 0xff

	raw := func(method uint16, claimed uint64) []byte {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		w, err := z.CreateRaw(&zip.FileHeader{Name: "worker.js", Method: method, CompressedSize64: 1, UncompressedSize64: claimed})
		require.NoError(t, err)
		_, err = w.Write([]byte("x"))
		require.NoError(t, err)
		require.NoError(t, z.Close())
		return buf.Bytes()
	}

	type testCase struct {
		data []byte
		want error
		says string
	}
	cases := map[string]testCase{
		"not a zip":            {[]byte("this is not a zip"), warp.ErrBadArchive, "zip"},
		"no manifest":          {zipOf(t, map[string][]byte{"worker.js": worker}, zip.Deflate), warp.ErrBadArchive, "no manifest.json"},
		"a manifest not JSON":  {zipOf(t, map[string][]byte{archive.ManifestName: []byte("{"), "worker.js": worker}, zip.Deflate), warp.ErrBadArchive, "its manifest"},
		"a newer format":       {zipOf(t, map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "worker.js", archive.Format+1), "worker.js": worker}, zip.Deflate), warp.ErrArchiveFormat, fmt.Sprintf("format %d", archive.Format+1)},
		"no entry":             {zipOf(t, map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "main.js", archive.Format), "worker.js": worker}, zip.Deflate), warp.ErrNoEntry, `"main.js"`},
		"an unknown language":  {zipOf(t, map[string][]byte{archive.ManifestName: manifest("typescript", "worker.ts", archive.Format), "worker.ts": worker}, zip.Deflate), warp.ErrBadArchive, `"typescript"`},
		"an orphaned compile":  {zipOf(t, map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "worker.js", archive.Format), "worker.js": worker, "gone.js.wjs": nil}, zip.Deflate), warp.ErrBadArchive, "compiled form"},
		"a climbing member":    {zipOf(t, map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "worker.js", archive.Format), "worker.js": worker, "../x.js": nil}, zip.Deflate), warp.ErrBadArchive, "clean relative path"},
		"a damaged member":     {flipped, warp.ErrBadArchive, "worker.js"},
		"an unknown method":    {raw(99, 1), warp.ErrBadArchive, "algorithm"},
		"a member past budget": {raw(zip.Store, 1<<40), warp.ErrBadArchive, "unpacks to more than"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, hello)
			f.store.put("asset", c.data)
			_, err := f.tier.Start(t.Context(), f.spec)
			require.ErrorIs(t, err, c.want)
			require.ErrorContains(t, err, c.says)
		})
	}
}

func TestAnArchiveLargerThanTheCeilingIsRefused(t *testing.T) {
	f := newFixture(t, hello, warp.WithMaxArchive(64))
	_, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrBadArchive)
	require.ErrorContains(t, err, "larger than 64 bytes")

	members := map[string][]byte{archive.ManifestName: manifest(archive.JavaScript, "worker.js", archive.Format), "worker.js": []byte(hello + strings.Repeat(" ", 4096))}
	f = newFixture(t, hello, warp.WithMaxArchive(1024))
	f.store.put("asset", zipOf(t, members, zip.Deflate))
	_, err = f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrBadArchive, "it packs small and unpacks past the ceiling")
	require.ErrorContains(t, err, "unpacks to more than")
}

func TestAnArchiveFromAnotherToolStillReads(t *testing.T) {
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	type testCase struct{ name, body string }
	for _, m := range []testCase{
		{"lib/", ""}, {archive.ManifestName, string(manifest(archive.JavaScript, "worker.js", archive.Format))}, {"worker.js", hello},
	} {
		w, err := z.Create(m.name)
		require.NoError(t, err)
		_, err = w.Write([]byte(m.body))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	f := newFixture(t, hello)
	f.store.put("asset", buf.Bytes())
	require.Equal(t, "hello GET", string(serve(t, f.start(), get("/")).Body))

	buf.Reset()
	z = zip.NewWriter(&buf)
	for _, m := range []string{archive.ManifestName, "worker.js", "worker.js"} {
		w, err := z.Create(m)
		require.NoError(t, err)
		body := hello
		if m == archive.ManifestName {
			body = string(manifest(archive.JavaScript, "worker.js", archive.Format))
		}
		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, z.Close())
	f.store.put("asset", buf.Bytes())
	_, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, warp.ErrBadArchive)
	require.ErrorContains(t, err, `"worker.js" twice`)
}

// packCompiled is an archive of worker.js whose compiled form is unit.
func packCompiled(t *testing.T, unit []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, archive.Write(&buf, archive.JavaScript, "worker.js", map[string][]byte{
		"worker.js": []byte(hello), "worker.js.wjs": unit, "worker.js.map": []byte(`{"version":3}`),
	}))
	return buf.Bytes()
}

func TestAModuleRunsFromItsCompiledFormWhenOneShips(t *testing.T) {
	prog, err := engine.CompileModule("worker.js", strings.Replace(hello, "hello", "compiled", 1))
	require.NoError(t, err)
	unit, err := prog.Marshal()
	require.NoError(t, err)

	f := newFixture(t, hello)
	f.store.put("asset", packCompiled(t, unit))
	require.Equal(t, "compiled GET", string(serve(t, f.start(), get("/")).Body), "the unit ran, not the source beside it")
}

func TestACompiledFormThatDoesNotLoadStopsTheStart(t *testing.T) {
	script, err := engine.Compile("worker.js", `1 + 1`)
	require.NoError(t, err)
	asScript, err := script.Marshal()
	require.NoError(t, err)

	for name, unit := range map[string][]byte{"a script": asScript, "not a unit": []byte("not bytecode")} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, hello)
			f.store.put("asset", packCompiled(t, unit))
			_, err := f.tier.Start(t.Context(), f.spec)
			require.ErrorIs(t, err, warp.ErrCompiled)
			require.ErrorContains(t, err, "worker.js.wjs")
		})
	}
}

func TestARealmHookThatFailsStopsTheStart(t *testing.T) {
	refused := errors.New("the host refused the realm")
	f := newFixture(t, hello, warp.WithRealm(func(*engine.Runtime) error { return refused }))
	_, err := f.tier.Start(t.Context(), f.spec)
	require.ErrorIs(t, err, refused)
}
