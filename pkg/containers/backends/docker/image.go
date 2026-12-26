package docker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"

	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/taubyte/tau/pkg/containers/core"
	"github.com/taubyte/tau/pkg/containers/reserve"
	"github.com/taubyte/tau/pkg/netguard"
)

type dockerImage struct {
	backend *Backend
	name    string
}

func (i *dockerImage) Pull(ctx context.Context) error {
	if i.backend.client == nil {
		return fmt.Errorf("Docker client not initialized")
	}

	return i.backend.pull(ctx, i.name, nil)
}

// pull fetches an image from its registry, for the platforms given or the
// daemon's own.
func (b *Backend) pull(ctx context.Context, name string, platforms []ocispec.Platform) error {
	reader, err := b.client.ImagePull(ctx, name, client.ImagePullOptions{Platforms: platforms})
	if err != nil {
		return fmt.Errorf("failed to pull image %s: %w", name, err)
	}
	defer reader.Close()

	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		type streamErrorDetail struct {
			Message string `json:"message"`
		}
		type streamStatus struct {
			Error       string            `json:"error"`
			ErrorDetail streamErrorDetail `json:"errorDetail"`
		}
		var status streamStatus
		if err := json.Unmarshal(scanner.Bytes(), &status); err == nil {
			if status.Error != "" {
				return fmt.Errorf("docker pull failed: %s", status.Error)
			}
			if status.ErrorDetail.Message != "" {
				return fmt.Errorf("docker pull failed: %s", status.ErrorDetail.Message)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("failed to read pull response: %w", err)
	}

	return nil
}

// Build builds an image from a Dockerfile. The docker daemon builds natively,
// so the context tar is handed straight to it, unless the build is restricted:
// then what the daemon is sent is restrictContext's.
func (i *dockerImage) Build(ctx context.Context, input *core.DockerfileBuild) error {
	if i.backend.client == nil {
		return fmt.Errorf("Docker client not initialized")
	}

	if input == nil || input.Context == nil {
		return fmt.Errorf("build requires a context")
	}

	buildContext := input.Context

	buildOptions := client.ImageBuildOptions{
		Tags:       []string{i.name},
		Remove:     true,
		Dockerfile: input.DockerfileName(),
		Target:     input.Target,
	}
	for name, value := range input.Args {
		if buildOptions.BuildArgs == nil {
			buildOptions.BuildArgs = map[string]*string{}
		}
		buildOptions.BuildArgs[name] = &value
	}

	// A RUN step is a container of the daemon's own making, so the only handle
	// on its egress is the network it runs on. Same fail-closed rule as Create:
	// no firewall, no build.
	if input.RestrictEgress {
		if err := i.backend.ensureRestrictedNetwork(ctx); err != nil {
			return err
		}
		if _, err := net.InterfaceByName(restrictedBridge); err != nil {
			return fmt.Errorf("restricted egress needs the %s bridge in tau's own network namespace (a rootless docker keeps it in its own); refusing to fail open: %w", restrictedBridge, err)
		}
		if err := netguard.InstallBridgeFilter(restrictedBridge); err != nil {
			return fmt.Errorf("installing egress firewall (image not built): %w", err)
		}

		spooled, err := i.backend.restrictBuild(ctx, input, &buildOptions, "", reserve.Default)
		if err != nil {
			return err
		}
		defer spooled.remove()
		if buildContext, err = spooled.finish(); err != nil {
			return fmt.Errorf("spooling build context: %w", err)
		}
	}

	return i.backend.build(ctx, buildContext, buildOptions, input.Output)
}

// restrictBuild readies a restricted build once its firewall is in place: on
// the restricted network, with the classic builder, from the context
// restrictContext makes of the one given.
func (b *Backend) restrictBuild(ctx context.Context, input *core.DockerfileBuild, buildOptions *client.ImageBuildOptions, dir string, floor reserve.Floor) (*buildContext, error) {
	buildOptions.NetworkMode = restrictedNetwork
	// What restrictContext holds a Dockerfile to is what the classic builder
	// fetches; BuildKit is another builder with other rules.
	buildOptions.Version = build.BuilderV1
	return b.restrictContext(ctx, input.Context, input.DockerfileName(), input.Args, dir, floor)
}

// build sends the daemon a build and answers once it has finished, with the
// error the build stream reports. What the build says as it runs goes to out.
func (b *Backend) build(ctx context.Context, buildContext io.Reader, buildOptions client.ImageBuildOptions, out io.Writer) error {
	buildOptions.Context = buildContext

	buildResponse, err := b.client.ImageBuild(ctx, buildContext, buildOptions)
	if err != nil {
		return fmt.Errorf("failed to build image %s: %w", strings.Join(buildOptions.Tags, ", "), err)
	}
	defer buildResponse.Body.Close()

	scanner := bufio.NewScanner(buildResponse.Body)
	scanner.Split(bufio.ScanLines)

	for scanner.Scan() {
		line := scanner.Text()
		type streamErrorDetail struct {
			Message string `json:"message"`
		}
		type streamStatus struct {
			Stream      string            `json:"stream"`
			Error       string            `json:"error"`
			ErrorDetail streamErrorDetail `json:"errorDetail"`
		}
		var status streamStatus

		if err := json.Unmarshal([]byte(line), &status); err != nil {
			continue
		}

		if out != nil && status.Stream != "" {
			io.WriteString(out, status.Stream)
		}

		if status.Error != "" {
			return fmt.Errorf("docker build failed: %s", status.Error)
		}

		if status.ErrorDetail.Message != "" {
			return fmt.Errorf("docker build failed: %s", status.ErrorDetail.Message)
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("failed to read build response: %w", err)
	}

	return nil
}

// Save is the image by its id, so the archive names no reference: docker writes an
// OCI layout with its manifest.json beside it.
func (i *dockerImage) Save(ctx context.Context) (io.ReadCloser, error) {
	if i.backend.client == nil {
		return nil, fmt.Errorf("Docker client not initialized")
	}
	image, err := i.backend.client.ImageInspect(ctx, i.name)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect image %s: %w", i.name, err)
	}
	archive, err := i.backend.client.ImageSave(ctx, []string{image.ID})
	if err != nil {
		return nil, fmt.Errorf("failed to save image %s: %w", i.name, err)
	}
	return archive, nil
}

// Load has the daemon load the archive, then names what it loaded.
func (i *dockerImage) Load(ctx context.Context, archive io.Reader) error {
	if i.backend.client == nil {
		return fmt.Errorf("Docker client not initialized")
	}
	res, err := i.backend.client.ImageLoad(ctx, archive, client.ImageLoadWithQuiet(true))
	if err != nil {
		return fmt.Errorf("failed to load image %s: %w", i.name, err)
	}
	defer res.Close()
	loaded, err := loadedImage(res)
	if err != nil {
		return fmt.Errorf("failed to load image %s: %w", i.name, err)
	}
	if _, err := i.backend.client.ImageTag(ctx, client.ImageTagOptions{Source: loaded, Target: i.name}); err != nil {
		return fmt.Errorf("failed to name the image loaded as %s: %w", i.name, err)
	}
	return nil
}

// loadErrorDetail is the detail of an error a load's answer carries.
type loadErrorDetail struct {
	Message string `json:"message"`
}

// loadStatus is one line of a load's answer. The daemon says what it loaded on
// its stream, and a daemon on containerd's image store may say it as a status.
type loadStatus struct {
	Stream      string          `json:"stream"`
	Status      string          `json:"status"`
	Error       string          `json:"error"`
	ErrorDetail loadErrorDetail `json:"errorDetail"`
}

// loadedImage is the image a load's answer says it loaded: by its id when the
// archive named none, else by the first name it gave.
func loadedImage(answer io.Reader) (string, error) {
	var loaded string
	scanner := bufio.NewScanner(answer)
	for scanner.Scan() {
		var status loadStatus
		if err := json.Unmarshal(scanner.Bytes(), &status); err != nil {
			continue
		}
		switch {
		case status.Error != "":
			return "", fmt.Errorf("docker load failed: %s", status.Error)
		case status.ErrorDetail.Message != "":
			return "", fmt.Errorf("docker load failed: %s", status.ErrorDetail.Message)
		}
		for _, said := range []string{status.Stream, status.Status} {
			line := strings.TrimSpace(said)
			if id, ok := strings.CutPrefix(line, "Loaded image ID: "); ok && loaded == "" {
				loaded = id
			} else if name, ok := strings.CutPrefix(line, "Loaded image: "); ok && loaded == "" {
				loaded = name
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("failed to read load response: %w", err)
	}
	if loaded == "" {
		return "", errors.New("the daemon says it loaded no image")
	}
	return loaded, nil
}

// Exists checks the local images by reference filter, falling back to an inspect
// (the resolution "docker run" uses).
func (i *dockerImage) Exists(ctx context.Context) bool {
	if i.backend.client == nil {
		return false
	}

	res, err := i.backend.client.ImageList(ctx, client.ImageListOptions{
		Filters: client.Filters{}.Add("reference", i.name),
	})
	if err != nil {
		return false
	}

	if len(res.Items) == 0 {
		_, inspectErr := i.backend.client.ImageInspect(ctx, i.name)
		return inspectErr == nil
	}

	return true
}

func (i *dockerImage) Remove(ctx context.Context) error {
	if i.backend.client == nil {
		return fmt.Errorf("Docker client not initialized")
	}

	_, err := i.backend.client.ImageRemove(ctx, i.name, client.ImageRemoveOptions{
		Force:         false,
		PruneChildren: true,
	})

	if err != nil {
		return fmt.Errorf("failed to remove image %s: %w", i.name, err)
	}

	return nil
}

func (i *dockerImage) Name() string {
	return i.name
}

func (i *dockerImage) Digest(ctx context.Context) (string, error) {
	if i.backend.client == nil {
		return "", fmt.Errorf("Docker client not initialized")
	}

	image, err := i.backend.client.ImageInspect(ctx, i.name)
	if err != nil {
		return "", fmt.Errorf("failed to inspect image %s: %w", i.name, err)
	}

	if len(image.RepoDigests) > 0 {
		parts := strings.Split(image.RepoDigests[0], "@")
		if len(parts) == 2 {
			digest := strings.TrimPrefix(parts[1], "sha256:")
			return digest, nil
		}
	}

	digest := strings.TrimPrefix(image.ID, "sha256:")

	return digest, nil
}

func (i *dockerImage) Tags(ctx context.Context) ([]string, error) {
	if i.backend.client == nil {
		return nil, fmt.Errorf("Docker client not initialized")
	}

	image, err := i.backend.client.ImageInspect(ctx, i.name)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect image %s: %w", i.name, err)
	}

	return image.RepoTags, nil
}
