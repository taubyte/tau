//go:build dreaming

package dream_test

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/taubyte/tau/core/service"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/instance"
	nodeDream "github.com/taubyte/tau/instance/dream"
	schema "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
	manifests "github.com/taubyte/tau/services/manifests/client"
	buildDeploy "github.com/taubyte/tau/services/plm/deploy"
	"github.com/taubyte/tau/services/plm/run"
)

const viewsID = "2ab6378e-7b4a-81ac-b7dd-1eee3b5c1b73"

type configRepo struct{}

func (configRepo) Configures(context.Context, string, string) (bool, error) { return true, nil }

func (configRepo) Named(context.Context, string) (string, string, error) { return "acme", "views", nil }

type corpusCheckout struct{ dir string }

func (c corpusCheckout) Checkout(context.Context, string, string, string, string) (string, func(), error) {
	return c.dir, func() {}, nil
}

type anyZone struct{}

func (anyZone) Prove(context.Context, string, string) error { return nil }

type deployLog struct{ strings.Builder }

func (*deployLog) Asset(context.Context, string, io.Reader) error { return nil }

// deployAs runs the config push a cloud serving regions makes, into one cloud's manifests.
func deployAs(t *testing.T, n *nodeDream.Node, regions schema.Regions) string {
	t.Helper()
	d, err := buildDeploy.New(
		buildDeploy.WithProjects(configRepo{}),
		buildDeploy.WithCheckout(corpusCheckout{dir: projectDir("with/views")}),
		buildDeploy.WithManifests(n.Manifests().Local()),
		buildDeploy.WithRegions(regions),
		buildDeploy.WithDomains(anyZone{}),
	)
	require.NoError(t, err)
	var log deployLog
	require.NoError(t, planThenRun(t.Context(), d, run.Work{
		JobID: "job", RepositoryKey: "github.com/acme/views-config", Ref: "refs/heads/main",
		CommitSHA: "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c", ProjectID: viewsID, Attempt: 1,
	}, &log))
	return log.String()
}

func TestADroppedRegionStopsResolving(t *testing.T) {
	for _, region := range []string{"region-1", "region-2"} {
		t.Run(region, func(t *testing.T) {
			u, err := nodeDream.Start(t.Context(), t.Name(), nodeDream.Config{
				Services:  []string{service.Manifests},
				Configure: func(_ int, c *instance.Config) { c.Region = region },
			})
			require.NoError(t, err)
			t.Cleanup(u.Close)
			n := nodeOf(t, u, u.Pids()[0])
			reg := n.Manifests().Local()

			deployAs(t, n, schema.Preview("region-1", "region-2"))
			v, err := reg.ResolveView(t.Context(), viewsID, "prod", region)
			require.NoError(t, err)
			require.EqualValues(t, 1, v.Revision)

			require.Contains(t, deployAs(t, n, schema.Preview("region-1")), "published as revision 2")
			as, err := reg.Assigned(t.Context(), region)
			require.NoError(t, err)
			v, err = reg.ResolveView(t.Context(), viewsID, "prod", region)
			if region == "region-2" {
				require.ErrorIs(t, err, manifests.ErrNoView)
				require.Empty(t, as)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 2, v.Revision)
			require.Len(t, as, 1)
		})
	}
}
