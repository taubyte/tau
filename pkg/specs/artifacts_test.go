package specs_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	pb "github.com/taubyte/tau/pkg/proto/gen/tau/project/v1"
	"github.com/taubyte/tau/pkg/specs"
)

// project writes a project of nothing but its own document, yaml, and is its folder.
func project(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project.yaml"), []byte(yaml), 0o644))
	return dir
}

// WHAT A DEPLOYMENT KEEPS IS ITS ENVIRONMENT'S: the compile for an environment reads
// what the project says for it, and what it does not say is the region's.
func TestADeploymentKeepsWhatItsProjectSaysForItsEnvironment(t *testing.T) {
	dir := project(t, `name: kept
environments:
    prod:
        branches: [main]
    preview:
        branches: ["*"]
artifacts:
    versions: 10
    versions_preview: 2
    size: 2GB
`)
	prod := loadFixture(t, dir, "prod", "main").Artifacts()
	require.NotNil(t, prod.Versions)
	require.Equal(t, int64(10), *prod.Versions)
	require.NotNil(t, prod.Size)
	require.Equal(t, int64(2_000_000_000), *prod.Size)

	preview := loadFixture(t, dir, "preview", "feature").Artifacts()
	require.Equal(t, int64(2), *preview.Versions, "preview keeps its own count")
	require.Equal(t, int64(2_000_000_000), *preview.Size, "and the size every environment keeps")

	unsaid := loadFixture(t, project(t, `name: unsaid
environments:
    prod:
        branches: [main]
`), "prod", "main").Artifacts()
	require.Nil(t, unsaid.Versions, "the region's")
	require.Nil(t, unsaid.Size, "the region's")
}

// What a reader is handed is its own: the object it was read from stays as it was.
func TestWhatADeploymentKeepsIsACopy(t *testing.T) {
	versions, size := int64(3), int64(1<<20)
	p, err := published(t, &pb.Compiled{Object: &pb.Root{Id: "shop", Artifacts: &pb.RootArtifacts{Versions: &versions, Size: &size}}})
	require.NoError(t, err)
	a := p.Artifacts()
	*a.Versions, *a.Size = 9, 9
	require.Equal(t, specs.Artifacts{Versions: &versions, Size: &size}, p.Artifacts())
	require.Equal(t, int64(3), versions)

	only, err := published(t, &pb.Compiled{Object: &pb.Root{Id: "shop", Artifacts: &pb.RootArtifacts{Size: &size}}})
	require.NoError(t, err)
	require.Nil(t, only.Artifacts().Versions)
	require.Equal(t, size, *only.Artifacts().Size)
}
