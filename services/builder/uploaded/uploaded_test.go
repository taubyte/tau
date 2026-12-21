package uploaded

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/uploads"
	"github.com/taubyte/tau/services/builder/artifact"
	"github.com/taubyte/tau/services/builder/deploy"
)

const digestPattern = `^[0-9a-f]{64}$`

type forgeClone struct{ checked []string }

func (f *forgeClone) Checkout(_ context.Context, _, repo, _, commit string) (string, func(), error) {
	f.checked = append(f.checked, repo+"@"+commit)
	return "/from/the/forge", func() {}, nil
}

type machine struct{ made []artifact.Spec }

func (m *machine) Make(_ context.Context, spec artifact.Spec, _ io.Writer) (io.ReadCloser, error) {
	m.made = append(m.made, spec)
	return io.NopCloser(strings.NewReader("built here")), nil
}

func bundleOf(t *testing.T, recipe artifact.Spec, product string) *bytes.Buffer {
	t.Helper()
	tree := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tree, "project.yaml"), []byte("id: x"), 0o644))
	out := filepath.Join(t.TempDir(), "product")
	require.NoError(t, os.WriteFile(out, []byte(product), 0o644))
	var b bytes.Buffer
	require.NoError(t, uploads.PackBundle(&b, tree, []string{"project.yaml"}, map[string]string{recipe.Digest(): out}))
	return &b
}

func TestAnUploadIsAPushTheBuilderChecksOutAndBuildsFromWhatItCarries(t *testing.T) {
	root := filepath.Join(t.TempDir(), "uploads")
	d, err := uploads.Open(root)
	require.NoError(t, err)

	recipe := artifact.Spec{Path: "services/hello", Steps: []artifact.Step{{Name: "build", Image: "rust:1.90", Commands: []string{"cargo component build"}}}, Output: "out.wasm"}
	commit, err := d.Put("git.example/acme/shop", "refs/heads/main", bundleOf(t, recipe, "the developer's"))
	require.NoError(t, err)

	forge, own := &forgeClone{}, &machine{}
	checkout, engine := Checkout(d, forge), Engine(d, own)

	dir, done, err := checkout.Checkout(t.Context(), "project", "git.example/acme/shop", "main", commit)
	require.NoError(t, err)
	done()
	require.FileExists(t, filepath.Join(dir, "project.yaml"))

	recipe.Dir = dir
	product, err := engine.Make(t.Context(), recipe, io.Discard)
	require.NoError(t, err)
	body, err := io.ReadAll(product)
	product.Close()
	require.NoError(t, err)
	require.Equal(t, "the developer's", string(body))
	require.Empty(t, own.made, "nothing was built for an upload")

	// A RECIPE THE DEVELOPER DID NOT PLAN is not found, so an upload deploys
	// only what this cloud would have built.
	other := recipe
	other.Steps = []artifact.Step{{Name: "build", Image: "rust:1.90", Commands: []string{"cargo component build --release"}}}
	_, err = engine.Make(t.Context(), other, io.Discard)
	require.ErrorContains(t, err, "recipe other than the one this cloud planned")

	// Anything else is the forge's and the node's own.
	dir, _, err = checkout.Checkout(t.Context(), "project", "git.example/acme/shop", "main", strings.Repeat("1", 40))
	require.NoError(t, err)
	require.Equal(t, "/from/the/forge", dir)
	_, _, err = checkout.Checkout(t.Context(), "project", "git.example/acme/else", "main", commit)
	require.NoError(t, err)
	_, err = engine.Make(t.Context(), artifact.Spec{Dir: "/from/the/forge"}, io.Discard)
	require.NoError(t, err)
	require.Len(t, own.made, 1)
	require.Len(t, forge.checked, 2)

	// A SECOND DIRECTORY OVER THE SAME ROOT is the other half of the build reading
	// what the first kept.
	reader, err := uploads.Open(root)
	require.NoError(t, err)
	kept, done, err := Checkout(reader, forge).Checkout(t.Context(), "project", "git.example/acme/shop", "main", commit)
	require.NoError(t, err)
	done()
	require.FileExists(t, filepath.Join(kept, "project.yaml"))
	require.Len(t, forge.checked, 2, "and nothing more asked of the forge")
}

func TestACloudWithNoContainersDeclinesWhatWasNotUploaded(t *testing.T) {
	d, err := uploads.Open(filepath.Join(t.TempDir(), "uploads"))
	require.NoError(t, err)
	_, err = Engine(d, nil).Make(t.Context(), artifact.Spec{Dir: "/from/the/forge"}, io.Discard)
	require.ErrorIs(t, err, artifact.ErrNoEngine)
}

func TestAnUploadsProductsAreNamedByTheRecipesACloudWorksOut(t *testing.T) {
	const wasm = "../../../instance/dream/projects/with/function/wasm"
	recipes, err := Recipes(wasm, "main")
	require.NoError(t, err)
	require.Len(t, recipes, 1, "the one environment main feeds")
	require.Regexp(t, digestPattern, recipes["prod"]["hello-code"], "the package it builds, by the recipe a cloud runs")
	again, err := Recipes(wasm, "main")
	require.NoError(t, err)
	require.Equal(t, recipes, again, "one tree is one set of recipes")

	_, err = Recipes("../../../pkg/tcc/taubyte/v2/fixtures/basic", "main")
	require.ErrorIs(t, err, artifact.ErrNotBuiltHere, "a package a cloud refuses has no recipe")
	_, err = Recipes(t.TempDir(), "main")
	require.Error(t, err, "a tree with no project builds nothing")
}

func TestACodeRepositorysProductsAreNamedAgainstWhatIsPublished(t *testing.T) {
	const component = "../../../instance/dream/projects/with/component"
	projects, err := deploy.Compiled(schema.UnissuedProject, component, "main")
	require.NoError(t, err)
	deployments := make([]artifact.Deployment, 0, len(projects))
	for environment, p := range projects {
		deployments = append(deployments, artifact.Deployment{Environment: environment, Project: p})
	}

	recipes, err := CodeRecipes(deployments, "github.com/acme/handler", t.TempDir())
	require.NoError(t, err)
	require.Regexp(t, digestPattern, recipes["prod"]["handler"], "the package its source names this repository for")
	config, err := Recipes(component, "main")
	require.NoError(t, err)
	require.Empty(t, config, "and no push of the configuration builds it")

	others, err := CodeRecipes(deployments, "github.com/acme/other", t.TempDir())
	require.NoError(t, err)
	require.Empty(t, others, "a repository no package names builds nothing")
}
