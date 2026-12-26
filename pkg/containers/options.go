package containers

import (
	"bytes"
	"io"

	"github.com/taubyte/tau/utils/bundle"
)

/**************** Image Options ****************/

// ImageOption is a function to set configuration to the Image object.
type ImageOption func(*DockerImage) error

// Build returns an ImageOption to build a tarball of a Dockerfile
func Build(tarball io.Reader) ImageOption {
	return func(i *DockerImage) error {
		i.buildTarball = tarball
		return nil
	}
}

func Dockerfile(dockerfile string) ImageOption {
	return func(i *DockerImage) error {
		// create a tar of the dockerfile in memory
		var buf bytes.Buffer
		err := bundle.SingleFileTarball(dockerfile, &buf)
		if err != nil {
			return err
		}

		i.buildTarball = &buf
		return nil
	}
}

// BuildFile is where the Dockerfile is within the build's tarball; the default is
// "Dockerfile" at its root.
func BuildFile(name string) ImageOption {
	return func(i *DockerImage) error {
		i.dockerfile = name
		return nil
	}
}

// Target is the stage of a multi-stage Dockerfile the image is; the default is the
// last one.
func Target(stage string) ImageOption {
	return func(i *DockerImage) error {
		i.target = stage
		return nil
	}
}

// BuildArgs are the build's arguments, each read by an ARG of the Dockerfile.
func BuildArgs(args map[string]string) ImageOption {
	return func(i *DockerImage) error {
		i.args = args
		return nil
	}
}

// Rebuild builds the image from its tarball even when one by its name exists.
func Rebuild() ImageOption {
	return func(i *DockerImage) error {
		i.rebuild = true
		return nil
	}
}

func Output(output io.Writer) ImageOption {
	return func(i *DockerImage) error {
		i.output = output
		return nil
	}
}

/**************** Container Options ****************/

// RunOption sets how an instantiated container runs.
type RunOption func(*Container) error

// WorkDir sets the working directory of the container, where calls will be made.
func WorkDir(workDir string) RunOption {
	return func(c *Container) error {
		c.workDir = workDir
		return nil
	}
}

// Command sets the commands to be run by the container after being built.
func Command(cmd []string) RunOption {
	return func(c *Container) error {
		c.cmd = cmd
		return nil
	}
}

// Volume sets local directories to be volumed in the container.
func Volume(sourcePath, containerPath string) RunOption {
	return func(c *Container) error {
		c.volumes = append(c.volumes, volume{
			source: sourcePath,
			target: containerPath,
		},
		)
		return nil
	}
}

// ReadOnlyVolume mounts a local directory the container may read and not write.
func ReadOnlyVolume(sourcePath, containerPath string) RunOption {
	return func(c *Container) error {
		c.volumes = append(c.volumes, volume{source: sourcePath, target: containerPath, readOnly: true})
		return nil
	}
}

// RestrictedEgress makes the backend confine the container's network egress to
// the public internet — blocking node-local services, the cloud metadata
// endpoint, and private/link-local ranges. Set for any workload the node did not
// author — a build running a repository's own build.sh, a tenant's container.
// Enforcement is fail-closed: if the firewall cannot be installed the container
// is not started.
func RestrictedEgress() RunOption {
	return func(c *Container) error {
		c.restrictedEgress = true
		return nil
	}
}

// RestrictedBuildEgress confines a Dockerfile build's egress, the way
// RestrictedEgress does for a container it is the image of.
func RestrictedBuildEgress() ImageOption {
	return func(i *DockerImage) error {
		i.restrictedEgress = true
		return nil
	}
}

// Variable sets an environment variable in the container.
func Variable(key, value string) RunOption {
	return func(c *Container) error {
		c.env = append(c.env, toEnvFormat(key, value))
		return nil
	}
}

// Variables sets multiple environment variables in the container.
func Variables(vars map[string]string) RunOption {
	return func(c *Container) error {
		for key, value := range vars {
			c.env = append(c.env, toEnvFormat(key, value))
		}
		return nil
	}
}

func toEnvFormat(key, value string) string {
	return key + "=" + value
}
