package containers

import (
	"errors"
	"fmt"

	"github.com/taubyte/tau/pkg/containers/core"
)

// The sentinel is wrapped, not just printed: callers match these with
// errors.Is, which only sees an error joined in with %w.
const (
	errorBasicFormat     = "%w with: %w"
	errorImageFormat     = "%w for image `%s` with: %w"
	errorContainerFormat = "%w for container Id:`%s` image:`%s` with: %w"
)

var (
	ErrorImageOptions         = errors.New("image options failed")
	ErrorImageBuild           = errors.New("building image failed")
	ErrorImagePull            = errors.New("pulling image failed")
	ErrorClientPull           = errors.New("client pull failed")
	ErrorImageBuildDockerFile = errors.New("building Dockerfile failed")
	ErrorOptions              = errors.New("container options failed")
	ErrorCreate               = errors.New("creating container failed")
	ErrorStart                = errors.New("start container failed")
	ErrorWait                 = errors.New("container wait failed")
	ErrorInspect              = errors.New("inspecting container failed")
	ErrorExitCode             = errors.New("exit-code")
	ErrorLogs                 = errors.New("getting container logs failed")
	ErrBackendNotAvailable    = errors.New("backend not available on this platform")
)

func errorImageOptions(image string, err error) error {
	return fmt.Errorf(errorImageFormat, ErrorImageOptions, image, err)
}

func errorImageBuild(image string, err error) error {
	return fmt.Errorf(errorImageFormat, ErrorImageBuild, image, err)
}

func errorImagePull(image string, err error) error {
	return fmt.Errorf(errorImageFormat, ErrorImagePull, image, err)
}

func errorClientPull(err error) error {
	return fmt.Errorf(errorBasicFormat, ErrorClientPull, err)
}

func errorImageBuildDockerFile(err error) error {
	return fmt.Errorf(errorBasicFormat, ErrorImageBuildDockerFile, err)
}

func errorContainerOptions(image string, err error) error {
	return fmt.Errorf(errorImageFormat, ErrorOptions, image, err)
}

func errorContainerCreate(image string, err error) error {
	return fmt.Errorf(errorImageFormat, ErrorCreate, image, err)
}

func errorContainerStart(id core.ContainerID, image string, err error) error {
	return fmt.Errorf(errorContainerFormat, ErrorStart, id, image, err)
}

func errorContainerWait(id core.ContainerID, image string, err error) error {
	return fmt.Errorf(errorContainerFormat, ErrorWait, id, image, err)
}

func errorContainerInspect(id core.ContainerID, image string, err error) error {
	return fmt.Errorf(errorContainerFormat, ErrorInspect, id, image, err)
}

func errorContainerExitCode(id core.ContainerID, image string, code int) error {
	return fmt.Errorf("container Id:`%s` image:`%s` failed with %w:%d", id, image, ErrorExitCode, code)
}

func errorContainerLogs(id core.ContainerID, image string, err error) error {
	return fmt.Errorf(errorContainerFormat, ErrorLogs, id, image, err)
}
