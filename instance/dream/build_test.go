//go:build dreaming

package dream_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/taubyte/tau/core/service"

	"connectrpc.com/connect"
	gogit "github.com/go-git/go-git/v5"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/pkg/proto/codec"
	dreamv1 "github.com/taubyte/tau/pkg/proto/gen/tau/dream/v1"
	"github.com/taubyte/tau/pkg/proto/gen/tau/dream/v1/dreamv1connect"
	plmv1 "github.com/taubyte/tau/pkg/proto/gen/tau/plm/v1"
	storageService "github.com/taubyte/tau/services/storage"
)

// A PUSH IS BUILT THROUGH PLM, which hands it to a builder wherever one runs; either
// way it ends deployed in manifests, cloned from a folder that is never written.
func TestAPushIsBuiltWhereTheCloudBuilds(t *testing.T) {
	shared := []string{service.CM, service.Manifests, service.Auth, storageService.Descriptor.Name, service.Registry}
	for name, cfg := range map[string]nodeDream.Config{
		// No exclusion: one node runs plm and the builder it hands runs to.
		"plm and a builder on one node": {Services: append([]string{service.PLM, service.Builder}, shared...)},
		// Manifests, storage and the registry on the plm node alone, so the one the
		// builder publishes to is the one read.
		"through the plm node": {Copies: 2, Configure: func(index int, c *instance.Config) {
			c.Services = []string{service.Builder}
			if index == 0 {
				c.Services = append([]string{service.PLM}, shared...)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			placed := cfg.Configure
			cfg.Configure = func(index int, c *instance.Config) {
				if placed != nil {
					placed(index, c)
				}
				c.Region = "region-1"
			}
			u, err := nodeDream.Start(ctx, t.Name(), cfg)
			require.NoError(t, err)
			t.Cleanup(u.Close)

			const repository = "github.com/acme/placement"
			commit, err := u.Commit(repository, "main", projectDir("with/placement"))
			require.NoError(t, err)
			project, err := u.Import(ctx, "placement", repository)
			require.NoError(t, err)

			outs, err := u.Build(ctx, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: commit})
			require.NoError(t, err)
			out := only(t, outs)
			require.Equal(t, project, out.Project)
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
			require.Len(t, out.Environments, 1)
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Environments[0].GetStatus(), "%s", out.Environments[0].GetReason())
			require.Equal(t, "prod", out.Environments[0].GetEnvironment())

			_, err = nodeOf(t, u, u.Pids()[0]).Manifests().Local().Resolve(ctx, project, "prod")
			require.NoError(t, err, "what it built is what the register serves")
		})
	}
}

// only is the one outcome of a push of a repository one project links.
func only(t testing.TB, outs []nodeDream.Outcome) nodeDream.Outcome {
	t.Helper()
	require.Len(t, outs, 1, "a repository one project links is one outcome")
	return outs[0]
}

// A REPOSITORY TWO PROJECTS LINK is built for each: a push of it is a plan and a
// deployment for both, each its project's own.
func TestAPushOfARepositoryTwoProjectsLinkBuildsBoth(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{
		Services:  []string{service.PLM, service.Builder, service.CM, service.Manifests, service.Auth, storageService.Descriptor.Name, service.Registry},
		Configure: func(_ int, c *instance.Config) { c.Region = "region-1" },
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	const repository = "github.com/acme/placement"
	commit, err := u.Commit(repository, "main", projectDir("with/placement"))
	require.NoError(t, err)
	first, err := u.Import(ctx, "first", repository)
	require.NoError(t, err)
	second, err := u.Import(ctx, "second", repository)
	require.NoError(t, err)

	outs, err := u.Build(ctx, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: commit})
	require.NoError(t, err)
	require.Len(t, outs, 2)
	projects := []string{outs[0].Project, outs[1].Project}
	require.ElementsMatch(t, []string{first, second}, projects)
	require.NotEqual(t, outs[0].Plan.GetId(), outs[1].Plan.GetId())
	for _, out := range outs {
		require.Equal(t, out.Project, out.Plan.GetProjectId())
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
		require.Len(t, out.Environments, 1)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Environments[0].GetStatus(), "%s", out.Environments[0].GetReason())
		require.Equal(t, out.Project, out.Environments[0].GetProjectId())
		_, err := nodeOf(t, u, u.Pids()[0]).Manifests().Local().Resolve(ctx, out.Project, "prod")
		require.NoError(t, err, "each project is deployed")
	}
}

// A TAG FEEDS WHAT TAKES IT: alone, wherever its commit is; with branches, only when
// its commit is on one of them. A push that feeds nothing succeeds having built
// nothing.
func TestATagDeploysWhatItFeeds(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{
		Services: []string{service.PLM, service.Builder, service.CM, service.Manifests, service.Auth, storageService.Descriptor.Name, service.Registry},
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	const repository = "github.com/acme/tagged"
	dir := projectDir("with/environments/tagged")
	onMain, err := u.Commit(repository, "main", dir)
	require.NoError(t, err)
	offMain, err := u.Commit(repository, "feature/x", dir)
	require.NoError(t, err)
	project, err := u.Import(ctx, "tagged", repository)
	require.NoError(t, err)

	fed := func(t *testing.T, ref, commit string) []string {
		t.Helper()
		outs, err := u.Build(ctx, nodeDream.Push{Repository: repository, Ref: ref, Commit: commit})
		require.NoError(t, err)
		out := only(t, outs)
		require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
		var environments []string
		for _, job := range out.Environments {
			require.Equal(t, plmv1.JobStatus_JobStatusSuccess, job.GetStatus(), "%s", job.GetReason())
			environments = append(environments, job.GetEnvironment())
		}
		return environments
	}

	require.Equal(t, []string{"preview"}, fed(t, "refs/heads/main", onMain), "main alone feeds what takes branches and no tags")

	version, err := u.Tag(repository, "v1.2.3", onMain)
	require.NoError(t, err)
	require.Equal(t, "refs/tags/v1.2.3", version)
	require.Equal(t, []string{"production"}, fed(t, version, onMain), "a version on main")

	unreleased, err := u.Tag(repository, "v1.3.0", offMain)
	require.NoError(t, err)
	require.Empty(t, fed(t, unreleased, offMain), "a version off main feeds nothing, and that is no failure")

	nightly, err := u.Tag(repository, "nightly-20261222", offMain)
	require.NoError(t, err)
	require.Equal(t, []string{"nightly"}, fed(t, nightly, offMain), "a nightly wherever its commit is")

	for _, environment := range []string{"production", "nightly", "preview"} {
		_, err := nodeOf(t, u, u.Pids()[0]).Manifests().Local().Resolve(ctx, project, environment)
		require.NoError(t, err, "%s is deployed", environment)
	}

	_, err = u.Tag(repository, "v9", "1111111111111111111111111111111111111111")
	require.ErrorContains(t, err, "holds no commit")
	_, err = u.Tag("github.com/acme/none", "v9", onMain)
	require.ErrorContains(t, err, "the mirror's github.com/acme/none")
	_, err = u.Tag("not a key", "v9", onMain)
	require.ErrorContains(t, err, "is not a repository")
}

func TestAPushOfWhatTheMirrorDoesNotHoldFails(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{Services: []string{service.PLM, service.Builder, service.CM, service.Manifests, service.Auth, storageService.Descriptor.Name, service.Registry}})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	const repository = "github.com/acme/placement"
	_, err = u.Commit(repository, "main", projectDir("with/placement"))
	require.NoError(t, err)
	_, err = u.Import(ctx, "placement", repository)
	require.NoError(t, err)

	outs, err := u.Build(ctx, nodeDream.Push{Repository: repository, Ref: "refs/heads/main", Commit: "1111111111111111111111111111111111111111"})
	require.NoError(t, err)
	out := only(t, outs)
	require.Equal(t, plmv1.JobStatus_JobStatusFailed, out.Plan.GetStatus())
	require.Contains(t, out.Plan.GetReason(), "does not hold")
	require.Empty(t, out.Environments)
}

// AN UPLOADED BUILD IS WHAT RUNS: the tree and its product go through the upload
// door, the build records the product live, and the worker reads it from the
// records to answer the request.
func TestAnUploadedBuildIsWhatTheFunctionRuns(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{Services: []string{
		service.PLM, service.Builder, service.Manifests, service.Auth, service.Worker, service.Gateway,
		service.Database, service.Primitives, storageService.Descriptor.Name, service.Registry, service.CM,
	}})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	const repository = "github.com/acme/wasm"
	push, err := u.Upload(repository, "main", projectDir("with/function/wasm"), map[string]string{
		"hello-code": filepath.Join("..", "..", "pkg", "invoke", "wasm", "fixtures", "handler.wasm"),
	})
	require.NoError(t, err)
	_, err = u.Import(ctx, "wasm", repository)
	require.NoError(t, err)
	outs, err := u.Build(ctx, push)
	require.NoError(t, err)
	out := only(t, outs)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Plan.GetStatus(), "%s", out.Plan.GetReason())
	require.Len(t, out.Environments, 1)
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.Environments[0].GetStatus(), "%s", out.Environments[0].GetReason())

	r := &running{node: nodeOf(t, u, u.Pids()[0]), host: "hello.example.com"}
	got := r.ask(t, http.MethodGet, "/")
	require.Equal(t, 200, got.Code, "%s", got.Body.String())
	require.Equal(t, "/", got.Header().Get("x-path"), "the handler built, answering")
}

func TestAnUploadNamingAPackageTheTreeDoesNotBuildIsRefused(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Builder}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	_, err = u.Upload("github.com/acme/wasm", "main", projectDir("with/function/wasm"), map[string]string{"nobody": "x"})
	require.ErrorContains(t, err, "builds no package/nobody")
	_, err = u.Upload("github.com/acme/wasm", "main", t.TempDir(), nil)
	require.Error(t, err, "a tree with no project")
}

// A TOOL OUTSIDE THE PROCESS BUILDS AS A TEST DOES: DreamService is the cloud's
// own Commit, Import, Upload and Build, over the wire.
func TestACloudBuildsForAToolOverDreamService(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{
		Services:  []string{service.PLM, service.Builder, service.CM, service.Manifests, service.Auth, storageService.Descriptor.Name, service.Registry},
		Configure: func(_ int, c *instance.Config) { c.Region = "region-1" },
		Listen:    "127.0.0.1:0",
	})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	require.NotNil(t, u.Addr())
	dream := dreamv1connect.NewDreamServiceClient(http.DefaultClient, "http://"+u.Addr().String(), codec.Option())

	const repository = "github.com/acme/placement"
	dir, err := filepath.Abs(projectDir("with/placement"))
	require.NoError(t, err)
	_, err = dream.Build(ctx, connect.NewRequest(&dreamv1.Push{Repository: repository, Ref: "refs/heads/main", Commit: "1111111111111111111111111111111111111111"}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err), "a repository no project links is the build's own refusal: %v", err)
	require.ErrorContains(t, err, "not registered with this cloud")

	pushed, err := dream.Commit(ctx, connect.NewRequest(&dreamv1.CommitRequest{Repository: repository, Branch: "main", Dir: dir}))
	require.NoError(t, err)
	imported, err := dream.Import(ctx, connect.NewRequest(&dreamv1.ImportRequest{Name: "placement", Config: repository}))
	require.NoError(t, err)
	require.NotEmpty(t, imported.Msg.GetProject(), "auth issues the project its id")
	built, err := dream.Build(ctx, connect.NewRequest(pushed.Msg))
	require.NoError(t, err)
	require.Len(t, built.Msg.GetOutcomes(), 1)
	out := built.Msg.GetOutcomes()[0]
	require.Equal(t, imported.Msg.GetProject(), out.GetProjectId())
	require.Equal(t, plmv1.JobStatus_JobStatusSuccess, out.GetPlan().GetStatus(), "%s", out.GetPlan().GetReason())
	require.Len(t, out.GetEnvironments(), 1)

	_, err = dream.Upload(ctx, connect.NewRequest(&dreamv1.UploadRequest{Repository: repository, Branch: "main", Dir: dir, Built: map[string]string{"nobody": "x"}}))
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	uploaded, err := dream.Upload(ctx, connect.NewRequest(&dreamv1.UploadRequest{Repository: repository, Branch: "main", Dir: dir}))
	require.NoError(t, err)
	require.Equal(t, "refs/heads/main", uploaded.Msg.GetRef())
	_, err = dream.Commit(ctx, connect.NewRequest(&dreamv1.CommitRequest{Repository: "not a key", Branch: "main", Dir: dir}))
	require.Error(t, err)
	_, err = dream.Import(ctx, connect.NewRequest(&dreamv1.ImportRequest{Name: "placement"}))
	require.Error(t, err, "a project is imported from its repository")
}

func TestACloudThatCannotListenDoesNotStart(t *testing.T) {
	_, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests}, Listen: "nowhere:at:all"})
	require.ErrorContains(t, err, "DreamService")

	u, err := nodeDream.Start(t.Context(), t.Name()+"-quiet", nodeDream.Config{Services: []string{service.Manifests}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	require.Nil(t, u.Addr(), "a cloud named no Listen answers nowhere")
}

func TestACommitIsTheFolderAsItIsNow(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	require.Equal(t, strings.ToLower(t.Name()), u.Name(), "the cloud a cloud is, named as a cloud is")
	require.NotNil(t, u.CA())

	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "a", ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", "one"), []byte("1"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a", ".git", "HEAD"), []byte("not the tree"), 0o644))
	first, err := u.Commit("github.com/acme/app", "main", dir)
	require.NoError(t, err)

	require.NoError(t, os.RemoveAll(filepath.Join(dir, "a")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "two"), []byte("2"), 0o644))
	second, err := u.Commit("github.com/acme/app", "main", dir)
	require.NoError(t, err)
	require.NotEqual(t, first, second)

	held := filepath.Join(u.Mirror(), "github.com", "acme", "app")
	_, err = os.Stat(filepath.Join(held, "a"))
	require.True(t, os.IsNotExist(err), "what the folder no longer holds, the commit does not")
	got, err := os.ReadFile(filepath.Join(held, "two"))
	require.NoError(t, err)
	require.Equal(t, "2", string(got))

	// A COMMIT IS ITS BRANCH'S: one the mirror does not hold yet starts from where it
	// stands, and the branch it left is where it was.
	third, err := u.Commit("github.com/acme/app", "next", dir)
	require.NoError(t, err)
	fourth, err := u.Commit("github.com/acme/app", "main", dir)
	require.NoError(t, err)
	repo, err := gogit.PlainOpen(held)
	require.NoError(t, err)
	next, err := repo.Reference("refs/heads/next", true)
	require.NoError(t, err)
	require.Equal(t, third, next.Hash().String())
	main, err := repo.Reference("refs/heads/main", true)
	require.NoError(t, err)
	require.Equal(t, fourth, main.Hash().String())
	at, err := repo.CommitObject(main.Hash())
	require.NoError(t, err)
	require.Len(t, at.ParentHashes, 1)
	require.Equal(t, second, at.ParentHashes[0].String(), "main went on from its own commit, not next's")

	_, err = u.Commit("github.com/acme/app", "main", filepath.Join(dir, "gone"))
	require.Error(t, err, "a folder that is not there")
	_, err = u.Commit("not a key", "main", dir)
	require.ErrorContains(t, err, "is not a repository")

	require.NoError(t, os.WriteFile(filepath.Join(u.Mirror(), "github.com", "acme", "file"), nil, 0o644))
	_, err = u.Commit("github.com/acme/file", "main", dir)
	require.ErrorContains(t, err, "the mirror's github.com/acme/file", "a mirror holding a file where a repository goes")
}

func TestACloudWithNothingThatBuildsSaysSo(t *testing.T) {
	ctx := t.Context()
	u, err := nodeDream.Start(ctx, t.Name(), nodeDream.Config{Services: []string{service.Keyring}})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	_, err = u.Build(ctx, nodeDream.Push{Repository: "github.com/acme/app", Ref: "refs/heads/main", Commit: "1111111111111111111111111111111111111111"})
	require.ErrorContains(t, err, "no node runs plm", "a push is built through plm")
	_, err = u.Import(ctx, "app", "github.com/acme/app")
	require.ErrorContains(t, err, "no node runs auth")
	_, err = u.Upload("github.com/acme/code", "main", t.TempDir(), nil)
	require.ErrorContains(t, err, "no node runs manifests", "a code repository's recipes are what its project publishes")
}

func TestACodeRepositoryNoProjectLinksIsNotUploaded(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests, service.Auth}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	_, err = u.Upload("github.com/acme/code", "main", t.TempDir(), nil)
	require.ErrorContains(t, err, "is linked to no project")
}

func TestAFolderHoldingALinkToNothingIsNotCommitted(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests}})
	require.NoError(t, err)
	t.Cleanup(u.Close)

	dir := t.TempDir()
	require.NoError(t, os.CopyFS(dir, os.DirFS(projectDir("with/placement"))))
	require.NoError(t, os.Symlink(filepath.Join(dir, "nowhere"), filepath.Join(dir, "dangling")))
	_, err = u.Commit("github.com/acme/placement", "main", dir)
	require.ErrorContains(t, err, "dangling", "a file the folder names and cannot give")
	_, err = u.Upload("github.com/acme/placement", "main", dir, nil)
	require.NoError(t, err, "an upload carries a folder's regular files, as `tau build` packs one")
}

func TestABuildItsCallerGaveUpOnIsNotQueued(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.PLM, service.Manifests}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = u.Build(gone, nodeDream.Push{Repository: "github.com/acme/app", Ref: "refs/heads/main", Commit: "1111111111111111111111111111111111111111"})
	require.ErrorIs(t, err, context.Canceled)
}

func TestAMirrorRepositoryWithNoWorkingTreeTakesNoCommit(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests}})
	require.NoError(t, err)
	t.Cleanup(u.Close)
	_, err = gogit.PlainInit(filepath.Join(u.Mirror(), "github.com", "acme", "bare"), true)
	require.NoError(t, err)
	_, err = u.Commit("github.com/acme/bare", "main", projectDir("with/placement"))
	require.ErrorIs(t, err, gogit.ErrIsBareRepository)
}

func TestAClosedCloudBuildsNothing(t *testing.T) {
	u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{Services: []string{service.Manifests}})
	require.NoError(t, err)
	u.Close()
	_, err = u.Build(t.Context(), nodeDream.Push{Repository: "github.com/acme/app", Ref: "refs/heads/main", Commit: "1111111111111111111111111111111111111111"})
	require.ErrorContains(t, err, "no node builds nothing")
}
