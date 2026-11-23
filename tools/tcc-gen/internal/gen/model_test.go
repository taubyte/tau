package gen

import (
	"testing"

	"github.com/stretchr/testify/require"

	v2 "github.com/taubyte/tau/pkg/tcc/taubyte/v2/schema"
)

// Pins model.go's type decisions against the real vocabulary.

func modelOf(t *testing.T) (*model, map[string]*typeDef) {
	t.Helper()
	var kinds []string
	for _, g := range v2.GenerationRoot() {
		if name, _ := g.Match.(string); name != "" && len(g.Children) > 0 {
			kinds = append(kinds, name)
		}
	}
	m := buildModel(v2.GenerationRoot(), kinds, reservedNames("specs"))
	byName := map[string]*typeDef{}
	for _, td := range m.order {
		byName[td.name] = td
	}
	return m, byName
}

func memberOf(t *testing.T, td *typeDef, name string) member {
	t.Helper()
	for _, mem := range td.members {
		if mem.name == name {
			return mem
		}
	}
	t.Fatalf("%s has no field %s", td.name, name)
	return member{}
}

func TestANestedGroupIsEntriesNotFields(t *testing.T) {
	for _, l := range Locations(v2.GenerationRoot(), "service") {
		require.NotEqual(t, "number", l.Path(), "a port's number is not the service's")
	}

	_, types := modelOf(t)
	ports := memberOf(t, types["Service"], "Ports")
	require.Equal(t, "map[string]ServicePortsEntry", ports.goType())

	steps := memberOf(t, types["Workflow"], "Steps")
	require.Equal(t, "[]WorkflowStepsEntry", steps.goType(), "a DefineList is ordered")
	require.True(t, steps.sub.list)
}

func TestSharedBlocksAreFoundNotListed(t *testing.T) {
	_, types := modelOf(t)

	for _, kind := range []string{"Function", "Storage", "Workflow"} {
		require.Equal(t, "Authorizer", memberOf(t, types[kind], "Authorizer").goType(), kind)
	}
	require.Equal(t, "Instances", memberOf(t, types["Database"], "Instances").goType())
	require.Equal(t, "Authorizer", memberOf(t, types["Cache"], "Authorizer").goType())
	require.Equal(t, "Authorizer", memberOf(t, types["Proxy"], "Authorizer").goType(),
		"the gateway's and the proxy's authorizers are one declaration")
	require.Equal(t, "Authorizer", memberOf(t, types["Gateway"], "Authorizer").goType())
	require.Equal(t, "map[string]VariablesEntry", memberOf(t, types["Package"], "Variables").goType(),
		"a package's values are a workload's shape, so one entry")

	require.Equal(t, "FunctionExecution", memberOf(t, types["Function"], "Execution").goType(),
		"a function's execution is not a service's")
	require.Equal(t, "ServiceExecution", memberOf(t, types["Service"], "Execution").goType())

}

func TestACoreNameIsNotShadowed(t *testing.T) {
	// No block of the vocabulary is named after a core declaration today, so the
	// core is given one a shared block is named after.
	reserved := reservedNames("specs")
	require.True(t, reserved["Host"], "the core's own names are reserved")
	reserved["Router"] = true
	var kinds []string
	for _, g := range v2.GenerationRoot() {
		if name, _ := g.Match.(string); name != "" && len(g.Children) > 0 {
			kinds = append(kinds, name)
		}
	}
	m := buildModel(v2.GenerationRoot(), kinds, reserved)
	for _, td := range m.order {
		if td.name == "Proxy" {
			require.Equal(t, "RouterBlock", memberOf(t, td, "Router").goType())
			return
		}
	}
	t.Fatal("no proxy in the model")
}

func TestABlockOfDefaultsHasNoDeclared(t *testing.T) {
	_, types := modelOf(t)
	// No block of the vocabulary is all defaults today; one made of a defaulted mode
	// alone, as a proxy's tls was, is carried by every resource.
	defaulted := &typeDef{role: "block", name: "ProxyTls", key: "tls", owners: []*typeDef{types["Proxy"]}}
	defaulted.members = []member{memberOf(t, types["ProxyTls"], "Mode")}
	require.Contains(t, string(defaulted.render()), "EVERY FIELD IN IT IS DEFAULTED")
	require.NotContains(t, string(defaulted.render()), "Declared bool")

	// A proxy's tls carries its default certificate, which nothing defaults.
	require.True(t, types["ProxyTls"].hasDeclared)

	// A checkpoint's interval is defaulted and its rpo budget is not, so the
	// budget is the evidence.
	cp := types["VolumeCheckpoint"]
	require.Equal(t, [][]string{{"checkpoint", "rpo_budget"}}, cp.declared)

	live := types["ServiceLiveness"]
	require.True(t, live.hasDeclared)
	for _, k := range live.declared {
		require.NotEqual(t, []string{"liveness", "failures"}, k, "a defaulted field is not evidence")
	}
}

func TestTheShortFormIsTheBlocksValue(t *testing.T) {
	_, types := modelOf(t)
	v := memberOf(t, types["PackageSource"], "Value")
	require.Equal(t, []string{"source"}, v.key)
}

func TestConstantsAreNamedFromTheSchema(t *testing.T) {
	m, types := modelOf(t)

	got := map[string]string{}
	for _, td := range m.order {
		for _, c := range td.constants() {
			got[c.name] = c.value
		}
	}
	require.Equal(t, `"queue/max_attempts"`, got["SyncQueueKeyMaxAttempts"])
	require.Equal(t, `"sql"`, got["DatabaseTypeSql"])
	require.Equal(t, `"verify-full"`, got["DatabaseSqlTlsVerifyFull"])
	require.Equal(t, `"router"`, got["GatewayRoutingRouter"])
	require.Equal(t, `"POST"`, got["GatewayRoutesEntryMethodsPOST"], "a list of strings carries string values")
	require.NotNil(t, types["Model"])

	require.Contains(t, string(m.renderKindNames()), `KindService = "service"`)
}

func TestValueIdent(t *testing.T) {
	require.Equal(t, "VerifyFull", valueIdent("verify-full"))
	require.Equal(t, "MountRw", valueIdent("mount-rw"))
	require.Equal(t, "Empty", valueIdent("--"))
}

func TestATakenNameIsRefused(t *testing.T) {
	taken := map[string]bool{"Regions": true}
	require.Panics(t, func() { claim(taken, "Regions") })
	require.NotPanics(t, func() { claim(taken, "Instances") })
}
