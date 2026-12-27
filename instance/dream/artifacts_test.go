//go:build dreaming

package dream_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/containers"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	registry "github.com/taubyte/tau/services/registry/client"
	storageService "github.com/taubyte/tau/services/storage"
)

// keepingCloud is a cloud that builds a push and keeps what it built, and the
// registry as a client on it reaches it.
func keepingCloud(t *testing.T) (*nodeDream.Cloud, *registry.Client) {
	t.Helper()
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Container: containers.Docker, Services: []string{
		service.PLM, service.Builder, service.Auth, service.CM, service.Manifests, storageService.Descriptor.Name, service.Registry,
	}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	kept := registry.New(u.Peers()[0])
	t.Cleanup(func() { kept.Close() })
	return u, kept
}

// AN ENVIRONMENT KEEPS AS MANY BUILDS OF EACH RESOURCE AS ITS PROJECT SAYS FOR IT,
// and every build a revision manifests keeps runs. Pushed five times, prod keeping
// three where the project's other environments would keep ten: the two oldest builds
// are dropped once no kept revision runs them, and the three newest are kept.
func TestAnEnvironmentKeepsAsManyBuildsAsItsProjectSays(t *testing.T) {
	const (
		name    = "with/artifacts/versions"
		pkgID   = "4912949f-7349-4bcf-b161-8d79fa45cfc8"
		pushes  = 5
		keeps   = 3
		changed = "services/answer/src/index.js"
	)
	ctx := t.Context()
	u, kept := keepingCloud(t)
	tree := assembled(t, name)
	slug := importName(name)
	repository := "dream.test/" + slug + "/config"
	project, err := u.Import(ctx, slug, repository)
	require.NoError(t, err)

	source, err := os.ReadFile(filepath.Join(tree, changed))
	require.NoError(t, err)
	commits := make([]string, pushes)
	for i := range pushes {
		require.NoError(t, os.WriteFile(filepath.Join(tree, changed), append(source, []byte("\n// push "+strconv.Itoa(i)+"\n")...), 0o644))
		commits[i], err = u.Commit(repository, "main", tree)
		require.NoError(t, err)
		built1(t, u, name, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: commits[i]})
	}

	runs, _, err := nodeOf(t, u, u.Pids()[0]).Manifests().Local().Manifest(ctx, project, "prod")
	require.NoError(t, err)
	require.Equal(t, commits[pushes-1], runs.Builds[pkgID], "prod runs its newest build")
	for i, commit := range commits {
		id := registry.Identity{Project: project, Environment: "prod", Resource: pkgID, Commit: commit}
		if i < pushes-keeps {
			// The registry's periodic pass drops the last of them, once the final
			// publish leaves no kept revision running it.
			require.EventuallyWithT(t, func(c *assert.CollectT) {
				_, err := kept.Resolve(ctx, id)
				assert.ErrorIs(c, err, registry.ErrNotFound)
			}, 2*time.Minute, time.Second, "push %d's build is past the three prod keeps", i)
			continue
		}
		_, err := kept.Resolve(ctx, id)
		require.NoError(t, err, "push %d's build is one of the three prod keeps", i)
	}
}

// A BUILD PAST ITS ENVIRONMENT'S SIZE FAILS, saying why, and keeps and publishes
// nothing.
func TestABuildPastItsEnvironmentsSizeFails(t *testing.T) {
	const (
		name  = "with/artifacts/size"
		pkgID = "809fb286-c450-47a7-83e7-0371b3a3eff0"
	)
	ctx := t.Context()
	u, kept := keepingCloud(t)
	tree := assembled(t, name)
	slug := importName(name)
	repository := "dream.test/" + slug + "/config"
	project, err := u.Import(ctx, slug, repository)
	require.NoError(t, err)
	commit, err := u.Commit(repository, "main", tree)
	require.NoError(t, err)

	out := only(t, mustBuild(t, u, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: commit}))
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
	require.Len(t, out.Environments, 1)
	job := out.Environments[0]
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, job.GetStatus())
	require.Contains(t, job.GetReason(), registry.ErrOverSize.Error())
	require.Contains(t, job.GetReason(), "past its 1KiB")
	require.Contains(t, job.GetReason(), "3 copies, 1 regions", "counted for each copy the region keeps")

	_, err = kept.Resolve(ctx, registry.Identity{Project: project, Environment: "prod", Resource: pkgID, Commit: commit})
	require.ErrorIs(t, err, registry.ErrNotFound)
	_, err = nodeOf(t, u, u.Pids()[0]).Manifests().Local().Resolve(ctx, project, "prod")
	require.Error(t, err, "nothing is published")
}

// PROD KEEPS RUNNING ITS EARLIER BUILD WHEN A LATER ONE FAILS: a push lowering the
// environment's size below what its build takes fails that build at once, and what
// prod runs, and the build it runs, are as they were.
func TestProdKeepsRunningItsEarlierBuildWhenALaterOneFails(t *testing.T) {
	const (
		name    = "with/artifacts/size"
		pkgID   = "809fb286-c450-47a7-83e7-0371b3a3eff0"
		changed = "services/answer/src/index.js"
	)
	ctx := t.Context()
	u, kept := keepingCloud(t)
	tree := assembled(t, name)
	slug := importName(name)
	repository := "dream.test/" + slug + "/config"
	project, err := u.Import(ctx, slug, repository)
	require.NoError(t, err)

	declared, err := os.ReadFile(filepath.Join(tree, "project.yaml"))
	require.NoError(t, err)
	roomy := strings.Replace(string(declared), "size: 1KiB", "size: 1GiB", 1)
	require.NotEqual(t, string(declared), roomy)
	require.NoError(t, os.WriteFile(filepath.Join(tree, "project.yaml"), []byte(roomy), 0o644))
	first, err := u.Commit(repository, "main", tree)
	require.NoError(t, err)
	built1(t, u, name, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: first})
	manifests := nodeOf(t, u, u.Pids()[0]).Manifests().Local()
	before, _, err := manifests.Manifest(ctx, project, "prod")
	require.NoError(t, err)
	require.Equal(t, first, before.Builds[pkgID])

	source, err := os.ReadFile(filepath.Join(tree, changed))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(tree, changed), append(source, []byte("\n// a later push\n")...), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(tree, "project.yaml"), declared, 0o644))
	later, err := u.Commit(repository, "main", tree)
	require.NoError(t, err)
	out := only(t, mustBuild(t, u, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: later}))
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
	require.Len(t, out.Environments, 1)
	job := out.Environments[0]
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, job.GetStatus())
	require.Contains(t, job.GetReason(), registry.ErrOverSize.Error())
	require.Contains(t, job.GetReason(), "past its 1KiB", "held to the size its own push declares")

	_, err = kept.Resolve(ctx, registry.Identity{Project: project, Environment: "prod", Resource: pkgID, Commit: later})
	require.ErrorIs(t, err, registry.ErrNotFound)
	_, err = kept.Resolve(ctx, registry.Identity{Project: project, Environment: "prod", Resource: pkgID, Commit: first})
	require.NoError(t, err, "the build prod runs is kept")
	after, _, err := manifests.Manifest(ctx, project, "prod")
	require.NoError(t, err)
	require.Equal(t, before, after, "prod runs what it ran")
}

// mustBuild is the outcomes of a push, however its jobs ended.
func mustBuild(t testing.TB, u *nodeDream.Cloud, push nodeDream.Push) []nodeDream.Outcome {
	t.Helper()
	outs, err := u.Build(t.Context(), push)
	require.NoError(t, err)
	return outs
}

// AN ENVIRONMENT KEEPS SOMETHING, IN SOME ROOM: a count or a size below one is
// refused where it is written.
func TestAnEnvironmentKeepingNothingIsRefused(t *testing.T) {
	refusedAtCompile(t, []refusal{
		{"refused/artifacts/versions", "6e83c7e7-b43c-4b9e-a47f-e86e7094e5f4", "value must be >= 1"},
		{"refused/artifacts/size", "eb2f492f-c6a5-4280-9beb-ab9be4431793", `size "0B" must be at least 1 bytes`},
	})
}
