package corpustest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAProjectIsAssembledWithTheSourceEachPackageBuilds(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, Assemble(Dir("with/function/wasm"), dir))
	require.FileExists(t, filepath.Join(dir, "project.yaml"))
	manifest, err := os.ReadFile(filepath.Join(dir, "services", "hello", "Cargo.toml"))
	require.NoError(t, err)
	require.Contains(t, string(manifest), `name = "handler"`, "hello is the handler crate")
	require.FileExists(t, filepath.Join(dir, "services", "hello", "src", "lib.rs"))
	require.DirExists(t, filepath.Join(dir, "wit"))

	scripted := t.TempDir()
	require.NoError(t, Assemble(Dir("with/function/js"), scripted))
	require.DirExists(t, filepath.Join(scripted, "services", "answer"), "a script is its warp fixture")

	languages := t.TempDir()
	require.NoError(t, Assemble(Dir("with/languages"), languages))
	require.DirExists(t, filepath.Join(languages, "services", "golang"), "a language is its directory")

	image := t.TempDir()
	require.NoError(t, Assemble(Dir("with/package/dockerfile"), image))
	require.FileExists(t, filepath.Join(image, "services", "site", "Dockerfile"), "an image's source is its Dockerfile's context")
	require.FileExists(t, filepath.Join(image, "services", "site", ".dockerignore"), "with what it leaves out")
}

func TestASourceNothingBuildsIsLeftEmpty(t *testing.T) {
	from := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(from, "package.yaml"), []byte("source: services/nothing\n"), 0o644))
	dir := t.TempDir()
	require.NoError(t, Assemble(from, dir))
	require.NoDirExists(t, filepath.Join(dir, "services", "nothing"))
	require.DirExists(t, filepath.Join(dir, "wit"), "the world is there for whatever does build")

	bare := t.TempDir()
	require.NoError(t, Assemble(Dir("with/placement"), bare))
	require.NoDirExists(t, filepath.Join(bare, "wit"), "a project building nothing needs no world")
}

func TestACodeRepositoryIsTheCrateAtItsPath(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, Assemble(Dir("with/component"), dir))
	codes, err := CodeOf(dir)
	require.NoError(t, err)
	require.Equal(t, []Code{{URL: "https://github.com/acme/handler", Name: "handler", Path: "services/handler"}}, codes)

	repo := t.TempDir()
	require.NoError(t, codes[0].Assemble(repo))
	require.FileExists(t, filepath.Join(repo, "services", "handler", "Cargo.toml"))
	require.DirExists(t, filepath.Join(repo, "wit"))
}

func TestWhatCannotBeReadIsRefused(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	require.Error(t, Assemble(missing, t.TempDir()))
	_, err := CodeOf(missing)
	require.Error(t, err)
	require.Error(t, Crate("no-such-crate", t.TempDir()))
	require.Error(t, Code{Path: "services/no-such-crate"}.Assemble(t.TempDir()))

	dangling := t.TempDir()
	require.NoError(t, os.Symlink(filepath.Join(dangling, "nowhere"), filepath.Join(dangling, "package.yaml")))
	require.Error(t, Assemble(dangling, t.TempDir()))
	_, err = CodeOf(dangling)
	require.Error(t, err)
}
