package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestARootlessModeNamesItself(t *testing.T) {
	for mode, name := range map[RootlessMode]string{
		RootlessModeAuto:     "auto",
		RootlessModeEnabled:  "enabled",
		RootlessModeDisabled: "disabled",
		RootlessMode(42):     "unknown",
	} {
		require.Equal(t, name, mode.String())
	}
}

func TestAConfigNamesTheBackendItOpens(t *testing.T) {
	require.Equal(t, BackendTypeContainerd, ContainerdConfig{}.BackendType())
	require.Equal(t, BackendTypeDocker, DockerConfig{}.BackendType())
}

func TestABuildReadsTheDockerfileItNamesOrDockerfile(t *testing.T) {
	require.Equal(t, "Dockerfile", (&DockerfileBuild{}).DockerfileName())
	require.Equal(t, "build/Containerfile", (&DockerfileBuild{Dockerfile: "build/Containerfile"}).DockerfileName())
}
