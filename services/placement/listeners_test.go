package placement

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/services/cm/settings"
	"github.com/taubyte/tau/services/placement/client"
)

// A proxy carries what placement has it carry: each proxy resource of the
// deployments placed in the region, on the proxy with the most room at first, on
// one more while every proxy carrying it is past the region's load, back to one
// once it is not, and on none once the deployment is withdrawn. Each change reaches
// a proxy that cached the answer before it.
func TestAProxyCarriesWhatPlacementHasItCarry(t *testing.T) {
	ctx := t.Context()
	region := settings.Defaults()
	region.PlacementLoad = 10
	c := newCloud(t, 1, region)
	const project = "5b2f0c1e-8a4d-4f6b-9c3e-2d7a1b8e4f60"
	compiled := corpus(t, project, "with/proxy")

	first, _ := c.outside("proxy")
	second, _ := c.outside("proxy")
	require.NoError(t, first.Update(ctx, "proxy", client.Report{Room: 0.9}))
	require.NoError(t, second.Update(ctx, "proxy", client.Report{Room: 0.5}))
	carries := func(cl *client.Client) []client.Listener {
		ls, err := cl.Listeners(ctx)
		require.NoError(t, err)
		return ls
	}
	require.Empty(t, carries(first), "nothing is placed in the region yet")

	c.place(project, 1, compiled, scales{
		"6042a9d3-158c-4c7b-b755-596d201fd3d0": {least: 1},
		"7a31792b-97f2-4aaf-8439-0d3f1ba48c9a": {least: 1},
		"b3189863-5e79-4425-8464-a8b059d9cf74": {least: 1},
		"6f7ee141-7543-4b04-a324-edfd22b43e07": {least: 1, most: 1},
	})
	raw := []client.Listener{{Project: project, Environment: "prod", Name: "raw"}}
	require.Eventually(t, func() bool { return reflect.DeepEqual(carries(first), raw) }, 10*time.Second, 20*time.Millisecond,
		"the proxy with the most room was not given the region's proxy")
	require.Empty(t, carries(second), "one proxy carries it at first")

	socket := []client.Placement{{Resource: "raw.example.com", Port: 40001, Protocol: "http", Transport: "tcp"}}
	require.NoError(t, first.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 50, Placements: socket}))
	require.Eventually(t, func() bool { return reflect.DeepEqual(carries(second), raw) }, 10*time.Second, 20*time.Millisecond,
		"no second proxy was given it once the first was past the load")
	require.Equal(t, raw, carries(first), "and the first keeps it")

	require.NoError(t, first.Update(ctx, "proxy", client.Report{Room: 0.9, Handling: 1, Placements: socket}))
	require.Eventually(t, func() bool { return len(carries(second)) == 0 }, 10*time.Second, 20*time.Millisecond,
		"the second proxy kept it once the first was under the load")

	c.withdraw(project, 2, compiled)
	require.Eventually(t, func() bool { return len(carries(first)) == 0 }, 10*time.Second, 20*time.Millisecond,
		"a withdrawn deployment's proxy was still carried")
}

func TestCarriedIsTheFirstNodesToUse(t *testing.T) {
	cs := []candidate{{peer: "a"}, {peer: "a"}, {peer: "b"}, {peer: "c"}}
	require.True(t, carried(cs, 2, "a"))
	require.True(t, carried(cs, 2, "b"))
	require.False(t, carried(cs, 2, "c"))
	require.False(t, carried(cs, 0, "a"))
}
