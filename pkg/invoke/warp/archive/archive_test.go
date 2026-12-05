package archive

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"runtime/debug"
	"testing"

	"github.com/stretchr/testify/require"

	engine "github.com/samyfodil/warp/js"
)

func unpack(t *testing.T, data []byte) (*zip.Reader, map[string][]byte) {
	t.Helper()
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	out := map[string][]byte{}
	for _, f := range z.File {
		rc, err := f.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(rc)
		require.NoError(t, err)
		require.NoError(t, rc.Close())
		out[f.Name] = body
	}
	return z, out
}

func TestAnArchiveCarriesItsManifestAndEveryFile(t *testing.T) {
	files := map[string][]byte{
		"worker.js":         []byte(`export default { fetch() {} }`),
		"chunks/a.js":       []byte(`export const a = 1`),
		"worker.js.map":     []byte(`{"version":3}`),
		"chunks/a.js.wjs":   []byte("compiled"),
		"lib/report.py":     []byte("x = 1"),
		"lib/report.py.wpy": []byte("compiled"),
		"assets/readme.txt": []byte("anything else the bundle needs"),
		"chunks/a.js.map":   []byte(`{}`),
		"worker.js.map.wjs": []byte("a file of any name"),
	}
	var buf bytes.Buffer
	require.NoError(t, Write(&buf, JavaScript, "worker.js", files))

	z, got := unpack(t, buf.Bytes())
	require.Equal(t, ManifestName, z.File[0].Name)
	for _, f := range z.File {
		require.Equal(t, zip.Deflate, f.Method, f.Name)
	}

	var m Manifest
	require.NoError(t, json.Unmarshal(got[ManifestName], &m))
	require.Equal(t, Manifest{Format: Format, Language: JavaScript, Entry: "worker.js", Engine: Current()}, m)
	delete(got, ManifestName)
	require.Equal(t, files, got)
}

func TestACompiledFormIsNamedAsWarpNamesItsLanguagesUnits(t *testing.T) {
	require.True(t, Known(JavaScript))
	require.True(t, Known(Python))
	require.False(t, Known("js"), "the package's word, not warp's")
	require.False(t, Known(""))

	require.Equal(t, "a.js.wjs", Compiled(JavaScript, "a.js"))
	require.Equal(t, "main.py.wpy", Compiled(Python, "main.py"))
	for name, want := range map[string]string{"a.js.wjs": "a.js", "a.mjs.wjs": "a.mjs", "main.py.wpy": "main.py", "a.map.wjs": "a.map"} {
		got, ok := SourceOf(name)
		require.True(t, ok, name)
		require.Equal(t, want, got)
	}
	for _, name := range []string{"a.js", "main.py", ".wjs", "a.wjs.map"} {
		_, ok := SourceOf(name)
		require.False(t, ok, name)
	}
}

func TestOneBuildIsOneDigest(t *testing.T) {
	files := map[string][]byte{"b.js": []byte("b"), "a.js": []byte("a"), "worker.js": []byte("w")}
	var one, two bytes.Buffer
	require.NoError(t, Write(&one, JavaScript, "worker.js", files))
	require.NoError(t, Write(&two, JavaScript, "worker.js", files))
	require.Equal(t, one.Bytes(), two.Bytes())

	z, _ := unpack(t, one.Bytes())
	var names []string
	for _, f := range z.File {
		names = append(names, f.Name)
	}
	require.Equal(t, []string{ManifestName, "a.js", "b.js", "worker.js"}, names)
}

func TestWriteRefusesWhatAReaderCouldNotUse(t *testing.T) {
	type testCase struct {
		language string
		entry    string
		files    map[string][]byte
		want     error
	}
	cases := map[string]testCase{
		"no entry":            {JavaScript, "worker.js", map[string][]byte{"other.js": nil}, ErrNoEntry},
		"a compiled entry":    {JavaScript, "worker.js.wjs", map[string][]byte{"worker.js": nil, "worker.js.wjs": nil}, ErrCompiledEntry},
		"no language":         {"typescript", "worker.ts", map[string][]byte{"worker.ts": nil}, ErrNoLanguage},
		"an orphaned compile": {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, "gone.js.wjs": nil}, ErrOrphanCompile},
		"an orphaned unit":    {Python, "main.py", map[string][]byte{"main.py": nil, "gone.py.wpy": nil}, ErrOrphanCompile},
		"the manifest's name": {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, ManifestName: nil}, ErrBadName},
		"an absolute name":    {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, "/etc/x.js": nil}, ErrBadName},
		"a backslash":         {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, `a\b.js`: nil}, ErrBadName},
		"an unclean name":     {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, "a//b.js": nil}, ErrBadName},
		"a climbing name":     {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, "../x.js": nil}, ErrBadName},
		"a parent name":       {JavaScript, "worker.js", map[string][]byte{"worker.js": nil, "..": nil}, ErrBadName},
		"an empty name":       {JavaScript, "", map[string][]byte{"": nil}, ErrBadName},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, Write(io.Discard, c.language, c.entry, c.files), c.want)
		})
	}
}

type failing struct{}

func (failing) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestAWriteThatFailsSaysSo(t *testing.T) {
	small := map[string][]byte{"worker.js": []byte("w")}
	require.ErrorContains(t, Write(failing{}, JavaScript, "worker.js", small), "disk full", "failing when the archive is finished")

	noise := make([]byte, 1<<20)
	random := rand.New(rand.NewPCG(1, 2))
	for i := range noise {
		noise[i] = byte(random.Uint32())
	}
	require.ErrorContains(t, Write(failing{}, JavaScript, "worker.js", map[string][]byte{"worker.js": noise}), "disk full",
		"failing while a member that does not compress is written")
}

func TestTheEngineIsTheOneThisBinaryLinks(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	require.True(t, ok)
	got := Current()
	require.Equal(t, engine.BytecodeVersion(), got.Bytecode)
	require.Equal(t, versionIn(info.Deps), got.Warp)
	require.NotEmpty(t, got.Warp, "this binary links warp")
}

func TestTheVersionComesFromTheModuleThatIsBuilt(t *testing.T) {
	require.Empty(t, versionIn(nil))
	require.Empty(t, versionIn([]*debug.Module{{Path: "other", Version: "v1.0.0"}}))
	require.Equal(t, "v0.1.0", versionIn([]*debug.Module{{Path: modulePath, Version: "v0.1.0"}}))
	require.Equal(t, "(devel)", versionIn([]*debug.Module{{
		Path: modulePath, Version: "v0.0.0", Replace: &debug.Module{Path: "../warp", Version: "(devel)"},
	}}))
}
