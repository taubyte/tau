package deploy_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	"github.com/taubyte/tau/services/builder/deploy"
)

func TestARegionThisCloudDoesNotServeIsRefusedByDefault(t *testing.T) {
	d, err := deploy.New(
		deploy.WithProjects(projects{}),
		deploy.WithCheckout(&checkout{dir: fixture(t, basicFixture)}),
		deploy.WithDomains(provenAll()),
	)
	require.NoError(t, err)
	var log out
	err = pushed(t.Context(), d, work(), &log)
	require.ErrorIs(t, err, deploy.ErrBroken)
	require.ErrorContains(t, err, `allows regions "region-1", "region-2", which this build does not serve`)
	require.Empty(t, log.deployed, "nothing was handed over")
}

func TestTheFixtureDeploysAsEachRegion(t *testing.T) {
	for _, region := range []string{"region-1", "region-2"} {
		t.Run(region, func(t *testing.T) {
			var log out
			require.NoError(t, pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithRegions(schema.WithRegion(region))),
				work(), &log))
			_, cut := viewFor(&log, region)
			require.True(t, cut)
		})
	}
}

// placesNothing places nothing anywhere, which is a cloud that cannot run the project.
type placesNothing struct{}

func (placesNothing) Place(schema.Placement) schema.Answer { return schema.Answer{} }
func (placesNothing) Allow([]string) []schema.Concern      { return nil }
func (placesNothing) Serves() []string                     { return nil }

func TestAnUnplaceableDeploymentHandsOverNothing(t *testing.T) {
	var log out
	err := pushed(t.Context(), builder(t, &checkout{dir: fixture(t, basicFixture)}, deploy.WithRegions(placesNothing{})),
		work(), &log)
	require.ErrorIs(t, err, deploy.ErrBroken)
	require.Contains(t, err.Error(), "is not placed anywhere")
	require.Empty(t, log.deployed)
}

func TestWithRegionsRefusesNil(t *testing.T) {
	_, err := deploy.New(deploy.WithRegions(nil))
	require.ErrorContains(t, err, "regions must not be nil")
}
