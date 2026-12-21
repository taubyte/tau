// Package uploaded is a builder's reading of a developer's upload (pkg/uploads): a push
// of an uploaded commit is a push. Two seams answer differently for one: the checkout
// is the unpacked tree, and the engine hands back the developer's product for the
// recipe the cloud planned. A product from any other recipe is not found.
package uploaded

import (
	"context"
	"fmt"
	"io"

	"github.com/taubyte/tau/pkg/git/repokey"
	"github.com/taubyte/tau/pkg/specs"
	"github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/pkg/uploads"
	"github.com/taubyte/tau/services/builder/artifact"
	"github.com/taubyte/tau/services/builder/deploy"
)

// Recipes is the recipe of each package a push of the configuration tree at dir to
// branch builds, by environment and then package name, worked out as a cloud's
// build works it out: the digest an upload names that package's product by. A
// package whose source is another repository is built by a push of that one
// (CodeRecipes). A recipe names no project, so the tree compiles as one not issued.
func Recipes(dir, branch string) (map[string]map[string]string, error) {
	projects, err := deploy.Compiled(schema.UnissuedProject, dir, branch)
	if err != nil {
		return nil, err
	}
	deployments := make([]artifact.Deployment, 0, len(projects))
	for environment, p := range projects {
		deployments = append(deployments, artifact.Deployment{Environment: environment, Project: p})
	}
	items, err := artifact.Plan(deployments, func(res specs.Buildable) (bool, error) { return res.Source.Git == "", nil })
	if err != nil {
		return nil, err
	}
	return recipesOf(items, dir)
}

// CodeRecipes is the recipe of each package of deployments a push of the code
// repository's tree at dir builds, by environment and then package name: a package
// whose source names that repository, planned against what is published, as a
// cloud's code build plans it.
func CodeRecipes(deployments []artifact.Deployment, repository, dir string) (map[string]map[string]string, error) {
	items, err := artifact.Plan(deployments, func(res specs.Buildable) (bool, error) {
		if res.Source.Git == "" {
			return false, nil
		}
		key, err := repokey.Parse(res.Source.Git)
		if err != nil {
			return false, fmt.Errorf("uploaded: package/%s names %q, which is not a repository: %w", res.Name, res.Source.Git, err)
		}
		return key.String() == repository, nil
	})
	if err != nil {
		return nil, err
	}
	return recipesOf(items, dir)
}

func recipesOf(items []artifact.Item, dir string) (map[string]map[string]string, error) {
	out := map[string]map[string]string{}
	for _, item := range items {
		spec, err := artifact.Recipe(item, dir)
		if err != nil {
			return nil, err
		}
		if out[item.Environment] == nil {
			out[item.Environment] = map[string]string{}
		}
		out[item.Environment][item.Name] = spec.Digest()
	}
	return out, nil
}

// Checkout is the uploaded commits of d in front of inner.
func Checkout(d *uploads.Dir, inner deploy.Checkout) deploy.Checkout { return checkout{d, inner} }

// Engine is the uploaded products of d in front of inner, which is nil on a cloud
// that runs no containers.
func Engine(d *uploads.Dir, inner artifact.Engine) artifact.Engine { return engine{d, inner} }

type checkout struct {
	d     *uploads.Dir
	inner deploy.Checkout
}

// Checkout is the unpacked tree for an uploaded commit, kept as long as the cloud
// keeps it, since a deploy and the build after it read the same tree.
func (c checkout) Checkout(ctx context.Context, projectID, repositoryKey, branch, commit string) (string, func(), error) {
	if repository, ok := c.d.Held(commit); ok && repository == repositoryKey {
		return c.d.Tree(commit), func() {}, nil
	}
	return c.inner.Checkout(ctx, projectID, repositoryKey, branch, commit)
}

type engine struct {
	d     *uploads.Dir
	inner artifact.Engine
}

// Make is the developer's product for the recipe this cloud planned, for a build of
// an uploaded tree, and the cloud's own engine for anything else.
func (e engine) Make(ctx context.Context, spec artifact.Spec, log io.Writer) (io.ReadCloser, error) {
	if commit, ok := e.d.Of(spec.Dir); ok {
		digest := spec.Digest()
		product, found := e.d.Product(commit, digest)
		if !found {
			return nil, fmt.Errorf("uploaded: the upload carries nothing built from recipe %s for %q: it was built from a recipe other than the one this cloud planned from the configuration it published", digest, spec.Path)
		}
		fmt.Fprintf(log, "taking the upload's product for recipe %s\n", digest)
		return product, nil
	}
	if e.inner == nil {
		return nil, fmt.Errorf("%w: this cloud runs no containers, so it builds only what a developer's `tau build` carried in", artifact.ErrNoEngine)
	}
	return e.inner.Make(ctx, spec, log)
}
