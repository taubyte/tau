package peertest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestANetworkIsReliableUnlessTheRunNamesFaults(t *testing.T) {
	t.Setenv(FaultsEnv, "")
	m, replay, err := network(t.Name())
	require.NoError(t, err)
	require.Empty(t, replay)
	require.NoError(t, m.Close())
	require.NotNil(t, Net(t))
}

// A RUN THAT NAMES A PROFILE SAYS HOW TO REPLAY IT: the profile and the seed, the
// run's own when it names none.
func TestARunNamingAProfileSaysHowToReplayIt(t *testing.T) {
	t.Setenv(FaultsEnv, "lossy")
	t.Setenv(SeedEnv, "42")
	m, replay, err := network(t.Name())
	require.NoError(t, err)
	require.Equal(t, "TAU_FAULTS=lossy TAU_FAULTS_SEED=42", replay)
	require.NoError(t, m.Close())
	require.NotNil(t, Net(t))

	t.Setenv(SeedEnv, "")
	_, replay, err = network(t.Name())
	require.NoError(t, err)
	require.Contains(t, replay, "TAU_FAULTS_SEED=")
}

func TestAnUnknownProfileOrSeedIsRefused(t *testing.T) {
	t.Setenv(FaultsEnv, "unheard-of")
	_, _, err := network(t.Name())
	require.ErrorContains(t, err, "unheard-of")

	t.Setenv(FaultsEnv, "lossy")
	t.Setenv(SeedEnv, "twelve")
	_, _, err = network(t.Name())
	require.ErrorContains(t, err, "twelve")
}
