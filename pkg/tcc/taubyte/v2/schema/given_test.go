package schema_test

import (
	"context"
	"errors"
	"testing"

	"github.com/spf13/afero"
	"gotest.tools/v3/assert"

	"github.com/taubyte/tau/pkg/tcc/interp"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// testProject is the id the cloud would issue the project a test compiles: the
// repository never holds one, so every compile is given it.
const testProject = "QmTz6X9hTn18fpKxrnbE3BvmkZHy3r1mRyHzfXK3gVZLxR"

func givenProject(t *testing.T, root string, opts ...schema.Option) (map[string]any, error) {
	t.Helper()
	fs := afero.NewMemMapFs()
	assert.NilError(t, afero.WriteFile(fs, "/project.yaml", []byte(root), 0o644))
	c, err := schema.New(append([]schema.Option{schema.WithVirtual(fs, "/")}, opts...)...)
	assert.NilError(t, err)
	obj, _, err := c.Compile(context.Background())
	if err != nil {
		return nil, err
	}
	return obj.Flat(), nil
}

// The project's id is the cloud's: the compile is given it, the repository never
// writes it, and a compile given none fails.
func TestTheProjectsIDIsGivenToTheCompile(t *testing.T) {
	const root = "name: shop\nenvironments:\n    prod:\n        branches: [\"*\"]\n"
	obj, err := givenProject(t, root, schema.WithProject(testProject))
	assert.NilError(t, err)
	project, _ := obj["object"].(map[string]any)
	assert.Equal(t, project["id"], testProject)

	_, err = givenProject(t, root)
	assert.Assert(t, errors.Is(err, interp.ErrNotGiven), "a compile given no project id: %v", err)

	_, err = givenProject(t, "id: "+testProject+"\n"+root, schema.WithProject(testProject))
	assert.ErrorContains(t, err, "given to the compile, not written in the project")
}
