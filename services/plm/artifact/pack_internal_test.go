package artifact

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/invoke"
	"github.com/taubyte/tau/pkg/invoke/warp"
	"github.com/taubyte/tau/pkg/invoke/warp/archive"
	"github.com/taubyte/tau/pkg/specs"
)

const echoBundle = `export default { async fetch(request) { return new Response(request.method + " " + await request.text()); } };
//# sourceMappingURL=worker.js.map
`

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
}

func warpSpec(output, language, entry string) Spec {
	return Spec{Type: specs.PackageTypeWarp, Output: output, Language: language, Entry: entry}
}

func packed(t *testing.T, dir string, spec Spec) []byte {
	t.Helper()
	product, err := product(dir, spec)
	require.NoError(t, err)
	defer product.Close()
	body, err := io.ReadAll(product)
	require.NoError(t, err)
	return body
}

func members(t *testing.T, packed []byte) map[string]string {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(packed), int64(len(packed)))
	require.NoError(t, err)
	out := map[string]string{}
	for _, f := range z.File {
		rc, err := f.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		rc.Close()
		out[f.Name] = string(body)
	}
	return out
}

type held []byte

func (h held) Read(context.Context, string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(h)), nil
}

func TestAJSBundleIsPackedIntoTheArchiveTheTierRuns(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "dist/worker.js", echoBundle)
	writeFile(t, dir, "dist/worker.js.map", `{"version":3,"sources":["../src/index.js"]}`)
	writeFile(t, dir, "dist/chunks/a.js", "export const a = 1")
	writeFile(t, dir, "src/index.js", "the source, outside the output")

	spec := warpSpec("dist", archive.JavaScript, "worker.js")
	archived := packed(t, dir, spec)
	got := members(t, archived)
	require.Len(t, got, 4, "the output, whole, and nothing outside it")
	require.Equal(t, echoBundle, got["worker.js"])
	require.Contains(t, got["worker.js.map"], `"version":3`)
	require.Equal(t, "export const a = 1", got["chunks/a.js"])

	var manifest archive.Manifest
	require.NoError(t, json.Unmarshal([]byte(got[archive.ManifestName]), &manifest))
	require.Equal(t, archive.Format, manifest.Format)
	require.Equal(t, archive.JavaScript, manifest.Language)
	require.Equal(t, "worker.js", manifest.Entry)

	require.Equal(t, archived, packed(t, dir, spec), "one build packs to one digest")

	tier, err := warp.New(held(archived), unread{})
	require.NoError(t, err)
	instance, err := tier.Start(t.Context(), invoke.Spec{Name: "shop/prod/function/echo", Runtime: warp.Name, Artifact: "bafyarchive"})
	require.NoError(t, err)
	t.Cleanup(func() { instance.Close() })
	res, err := instance.Serve(t.Context(), &invoke.Request{Method: "POST", Path: "/", Body: []byte("ping")})
	require.NoError(t, err)
	require.Equal(t, 200, res.Status)
	require.Equal(t, "POST ping", string(res.Body))
}

func TestABundleWithNoSourceMapIsPackedAlone(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "worker.mjs", echoBundle)

	got := members(t, packed(t, dir, warpSpec(".", archive.JavaScript, "worker.mjs")))
	require.Len(t, got, 2)
	require.Contains(t, got, "worker.mjs")
	require.Contains(t, got, archive.ManifestName)
}

func TestAPythonPackageIsPackedWithEveryModuleInItsOutput(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "src/main.py", "from tau import Response\nfrom answer import answer\n\nasync def on_fetch(request):\n    return Response(answer(request.method, await request.text()))\n")
	writeFile(t, dir, "src/answer.py", "def answer(method, body):\n    return f\"{method} {body}\"\n")
	writeFile(t, dir, "src/.git/HEAD", "a repository's own files are never packed")

	archived := packed(t, dir, warpSpec("src", archive.Python, "main.py"))
	got := members(t, archived)
	require.Len(t, got, 3)
	require.Contains(t, got, "answer.py")

	tier, err := warp.New(held(archived), unread{})
	require.NoError(t, err)
	instance, err := tier.Start(t.Context(), invoke.Spec{Name: "shop/prod/function/echo", Runtime: warp.Name, Artifact: "bafyarchive"})
	require.NoError(t, err)
	t.Cleanup(func() { instance.Close() })
	res, err := instance.Serve(t.Context(), &invoke.Request{Method: "POST", Path: "/", Body: []byte("ping")})
	require.NoError(t, err)
	require.Equal(t, "POST ping", string(res.Body))
}

func TestOnlyAWarpProductIsPacked(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "app.wasm", "\x00asm")

	for _, typ := range []string{"", specs.PackageTypeWasm} {
		product, err := product(dir, Spec{Type: typ, Output: "app.wasm"})
		require.NoError(t, err)
		body, err := io.ReadAll(product)
		require.NoError(t, err)
		product.Close()
		require.Equal(t, "\x00asm", string(body))
	}
}

func TestWhatAWarpBuildCannotBePackedFrom(t *testing.T) {
	type testCase struct {
		prepare func(t *testing.T, dir string)
		spec    Spec
		says    string
	}
	js := func(output, entry string) Spec { return warpSpec(output, archive.JavaScript, entry) }
	cases := map[string]testCase{
		"nothing at the output": {
			func(*testing.T, string) {}, js("dist", "worker.js"), `the build left nothing at "dist"`,
		},
		"a file at the output": {
			func(t *testing.T, dir string) { writeFile(t, dir, "dist", echoBundle) },
			js("dist", "worker.js"), `left a file at "dist"`,
		},
		"no entry in the output": {
			func(t *testing.T, dir string) { writeFile(t, dir, "dist/other.js", echoBundle) },
			js("dist", "worker.js"), `the entry is not one of the files: "worker.js"`,
		},
		"a language warp does not run": {
			func(t *testing.T, dir string) { writeFile(t, dir, "dist/worker.ts", echoBundle) },
			warpSpec("dist", "typescript", "worker.ts"), `javascript or python`,
		},
		"a link in the output": {
			func(t *testing.T, dir string) {
				writeFile(t, dir, "elsewhere.js", echoBundle)
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "dist"), 0o755))
				require.NoError(t, os.Symlink(filepath.Join(dir, "elsewhere.js"), filepath.Join(dir, "dist", "worker.js")))
			},
			js("dist", "worker.js"), `left "dist/worker.js" as a link`,
		},
		"a link where the source map goes": {
			func(t *testing.T, dir string) {
				writeFile(t, dir, "worker.js", echoBundle)
				require.NoError(t, os.Symlink("/etc/hostname", filepath.Join(dir, "worker.js.map")))
			},
			js(".", "worker.js"), `left "worker.js.map" as a link`,
		},
		"a bundle larger than the tier reads": {
			func(t *testing.T, dir string) {
				writeFile(t, dir, "worker.js", "")
				require.NoError(t, os.Truncate(filepath.Join(dir, "worker.js"), archive.DefaultMax+1))
			},
			js(".", "worker.js"), `"worker.js" makes the archive larger`,
		},
		"a module that makes it larger": {
			func(t *testing.T, dir string) {
				writeFile(t, dir, "worker.js", echoBundle)
				writeFile(t, dir, "worker.js.map", "")
				require.NoError(t, os.Truncate(filepath.Join(dir, "worker.js.map"), archive.DefaultMax-int64(len(echoBundle))+1))
			},
			js(".", "worker.js"), `"worker.js.map" makes the archive larger`,
		},
		"a path through a file": {
			func(t *testing.T, dir string) { writeFile(t, dir, "dist", "a file, not a directory") },
			js("dist/out", "worker.js"), `reading "dist/out"`,
		},
		"a module named as the manifest": {
			func(t *testing.T, dir string) { writeFile(t, dir, archive.ManifestName, echoBundle) },
			js(".", archive.ManifestName), `packing "."`,
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			c.prepare(t, dir)
			_, err := product(dir, c.spec)
			require.ErrorContains(t, err, c.says)
		})
	}
}

// unread is a vault holding no secret, for a function that reads none.
type unread struct{}

func (unread) SecretFor(context.Context, invoke.Grant) ([]byte, error) {
	return nil, errors.New("no secret is kept")
}
