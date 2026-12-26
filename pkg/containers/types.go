package containers

import (
	"io"

	"github.com/taubyte/tau/pkg/containers/core"
)

// MuxedReadCloser wraps the Read/Close methods for muxed logs.
type MuxedReadCloser struct {
	reader io.ReadCloser
}

// Client wraps the methods of the docker Client.
// It now uses a Backend internally for container operations.
type Client struct {
	backend        core.Backend // Lazily initialized when needed
	progressOutput bool
	// factories is what a backend is chosen from when none was given: those this
	// build carries unless set.
	factories factories
}

// volume defines the source and target to be volumed in the docker container.
type volume struct {
	source   string
	target   string
	readOnly bool
}

// Container wraps the methods of the docker container.
// It now uses a Backend internally for container operations.
type Container struct {
	backend core.Backend
	id      core.ContainerID
	// Keep old fields for backward compatibility with options
	image            *DockerImage // Kept for reference, but operations use backend
	cmd              []string
	volumes          []volume
	env              []string
	workDir          string
	restrictedEgress bool
}

// DockerImage wraps the methods of the docker image.
// It now uses a Backend internally for image operations.
type DockerImage struct {
	backend          core.Backend
	image            string
	buildTarball     io.Reader
	dockerfile       string
	target           string
	args             map[string]string
	output           io.Writer
	restrictedEgress bool
	rebuild          bool
	// Keep client reference for backward compatibility
	client *Client // Kept for reference, but operations use backend
}

// Close is a no-op for backward compatibility.
// The backend handles its own lifecycle and doesn't need explicit closing.
func (c *Client) Close() error {
	return nil
}

type PullStatus struct {
	Status         string          `json:"status"`
	ProgressDetail ProgressDetail  `json:"progressDetail"`
	Id             string          `json:"id"`
	Error          string          `json:"error"`
	ErrorDetail    PullErrorDetail `json:"errorDetail"`
}

type PullErrorDetail struct {
	Message string `json:"message"`
}

type ProgressDetail struct {
	Current int `json:"current"`
	Total   int `json:"total"`
}

type BuildStatus struct {
	Stream      string           `json:"stream"`
	Error       string           `json:"error"`
	ErrorDetail BuildErrorDetail `json:"errorDetail"`
}

type BuildErrorDetail struct {
	Message string `json:"message"`
}
