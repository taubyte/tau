package artifact_test

import (
	"archive/tar"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/pkg/containers/core"
	"github.com/taubyte/tau/services/builder/artifact"
)

// imageBackend is a backend that builds: it reads the context it is given, and its
// image saves as an archive naming what it was built from.
type imageBackend struct {
	hostBackend
	buildErr error
	saveErr  error

	built   []*core.DockerfileBuild
	context map[string]string
	named   []string
	removed []string
}

type builtImage struct {
	core.Image
	backend *imageBackend
	name    string
}

func (b *imageBackend) Capabilities() core.BackendCapabilities {
	return core.BackendCapabilities{SupportsBuild: true}
}
func (b *imageBackend) Image(name string) core.Image { return builtImage{backend: b, name: name} }

func (i builtImage) Exists(context.Context) bool { return false }
func (i builtImage) Build(_ context.Context, in *core.DockerfileBuild) error {
	b := i.backend
	b.built = append(b.built, in)
	b.named = append(b.named, i.name)
	b.context = map[string]string{}
	tr := tar.NewReader(in.Context)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return err
		}
		b.context[h.Name] = string(body) + h.Linkname
	}
	io.WriteString(in.Output, "Step 1/1 : FROM scratch\n")
	return b.buildErr
}
func (i builtImage) Save(context.Context) (io.ReadCloser, error) {
	if i.backend.saveErr != nil {
		return nil, i.backend.saveErr
	}
	return io.NopCloser(strings.NewReader("the archive of " + i.name)), nil
}
func (i builtImage) Remove(context.Context) error {
	i.backend.removed = append(i.backend.removed, i.name)
	return nil
}

// sourced is a package's source: a Dockerfile, what it copies, and a .dockerignore.
func sourced(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
	write("svc/build/Dockerfile", "FROM scratch\nCOPY www /www\n")
	write("svc/www/index.html", "hello")
	write("svc/secret.env", "TOKEN=1")
	write("svc/node_modules/x/index.js", "x")
	write("svc/node_modules/keep/index.js", "kept")
	write("svc/.dockerignore", "# what the image never sees\n*.env\nnode_modules\n!node_modules/keep\nbuild\n")
	require.NoError(t, os.Symlink("www/index.html", filepath.Join(dir, "svc", "index")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "outside"), []byte("not the context"), 0o644))
	return dir
}

// A DOCKERFILE IS BUILT INTO AN IMAGE from the package's source as its context, less
// what its .dockerignore names; the product is the image's archive, and closing it
// removes the image.
func TestMakeBuildsADockerfileIntoTheImagesArchive(t *testing.T) {
	backend := &imageBackend{}
	e, err := artifact.NewEngine(backend)
	require.NoError(t, err)

	var log strings.Builder
	product, err := e.Make(t.Context(), artifact.Spec{
		Dir:        sourced(t),
		Path:       "svc",
		Dockerfile: "build/Dockerfile",
		Target:     "serve",
		Variables:  map[string]string{"GREETING": "hi"},
	}, &log)
	require.NoError(t, err)
	body, err := io.ReadAll(product)
	require.NoError(t, err)
	require.Len(t, backend.named, 1)
	name := backend.named[0]
	require.Equal(t, "the archive of "+name, string(body))
	require.Empty(t, backend.removed, "the image stays until its archive is read")
	require.NoError(t, product.Close())
	require.Equal(t, []string{name}, backend.removed)
	require.Contains(t, log.String(), "Step 1/1", "the build's own output is the job's log")

	in := backend.built[0]
	require.True(t, in.RestrictEgress, "a Dockerfile's RUN is as untrusted as a step")
	require.Equal(t, "build/Dockerfile", in.Dockerfile)
	require.Equal(t, "serve", in.Target)
	require.Equal(t, map[string]string{"GREETING": "hi"}, in.Args, "a package's variables are its Dockerfile's arguments")
	require.Equal(t, map[string]string{
		".dockerignore":              "# what the image never sees\n*.env\nnode_modules\n!node_modules/keep\nbuild\n",
		"build/Dockerfile":           "FROM scratch\nCOPY www /www\n",
		"index":                      "www/index.html",
		"node_modules/keep/":         "",
		"node_modules/keep/index.js": "kept",
		"www/":                       "",
		"www/index.html":             "hello",
	}, backend.context, "the Dockerfile and .dockerignore go whatever it says, a link as a link, and nothing outside the source")

	again, err := e.Make(t.Context(), artifact.Spec{Dir: sourced(t), Path: "svc", Dockerfile: "build/Dockerfile"}, io.Discard)
	require.NoError(t, err)
	require.NoError(t, again.Close())
	require.NotEqual(t, name, backend.named[1], "each build names its image its own")
}

func TestMakeBuildsADockerfileWithNoDockerignoreWhole(t *testing.T) {
	backend := &imageBackend{}
	e, err := artifact.NewEngine(backend, artifact.OpenEgress())
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".dockerignore"), []byte("# nothing\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app"), []byte("x"), 0o644))

	product, err := e.Make(t.Context(), artifact.Spec{Dir: dir, Dockerfile: "Dockerfile"}, io.Discard)
	require.NoError(t, err)
	require.NoError(t, product.Close())
	require.False(t, backend.built[0].RestrictEgress, "a developer's own build reaches what it likes")
	require.Equal(t, map[string]string{".dockerignore": "# nothing\n", "Dockerfile": "FROM scratch\n", "app": "x"}, backend.context)
}

func TestMakeReportsAnImageItCouldNotBuildOrSave(t *testing.T) {
	backend := &imageBackend{buildErr: errors.New("RUN make: exit 2")}
	e, err := artifact.NewEngine(backend)
	require.NoError(t, err)
	_, err = e.Make(t.Context(), artifact.Spec{Dir: sourced(t), Path: "svc", Dockerfile: "build/Dockerfile"}, io.Discard)
	require.ErrorContains(t, err, "RUN make: exit 2")
	require.Empty(t, backend.removed)

	backend = &imageBackend{saveErr: errors.New("disk full")}
	e, err = artifact.NewEngine(backend)
	require.NoError(t, err)
	_, err = e.Make(t.Context(), artifact.Spec{Dir: sourced(t), Path: "svc", Dockerfile: "build/Dockerfile"}, io.Discard)
	require.ErrorContains(t, err, "disk full")
	require.Equal(t, backend.named, backend.removed, "an image that could not be saved is not left behind")

	backend = &imageBackend{}
	e, err = artifact.NewEngine(backend)
	require.NoError(t, err)
	dir := sourced(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "svc", ".dockerignore"), []byte("[\n"), 0o644))
	_, err = e.Make(t.Context(), artifact.Spec{Dir: dir, Path: "svc", Dockerfile: "build/Dockerfile"}, io.Discard)
	require.ErrorContains(t, err, ".dockerignore")
	require.Empty(t, backend.built, "a context that cannot be read builds nothing")
}

func TestAnImageRecipesDigestNamesItsDockerfileAndStage(t *testing.T) {
	spec := artifact.Spec{Dockerfile: "Dockerfile", Variables: map[string]string{"A": "1"}}
	staged := spec
	staged.Target = "serve"
	elsewhere := spec
	elsewhere.Dockerfile = "build/Dockerfile"
	require.NotEqual(t, spec.Digest(), staged.Digest())
	require.NotEqual(t, spec.Digest(), elsewhere.Digest())
	require.Equal(t, spec.Digest(), artifact.Spec{Dockerfile: "Dockerfile", Variables: map[string]string{"A": "1"}, Dir: "/elsewhere"}.Digest(),
		"where the checkout is is not the recipe")
	require.NotEqual(t, (artifact.Spec{}).Digest(), spec.Digest())
}
