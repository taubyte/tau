package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/instance/dream"
)

func described(services []service.Service) []service.Descriptor {
	out := make([]service.Descriptor, 0, len(services))
	for _, s := range services {
		out = append(out, s.Descriptor())
	}
	return out
}

// A dream runs the node taud runs: the same services, in the same order.
func TestADreamShipsWhatTaudShips(t *testing.T) {
	require.Equal(t, described(shipped()), described((dream.Shipped{}).Hand().All))
}

// Every service but plm runs when a file names none; plm listens where its config
// says and has no default.
func TestAnUnnamedListRunsEveryServiceButPLM(t *testing.T) {
	names := running()
	require.Len(t, names, len(shipped())-1)
	require.NotContains(t, names, service.PLM)
	require.Equal(t, service.Keyring, names[0], "the keyring first: the others seal their keys under it")
}

// Every service taud ships names itself with core's name for it, which is what
// everything naming a service uses.
func TestEveryShippedServiceIsNamedByCore(t *testing.T) {
	core := []string{
		service.Keyring, service.CM, service.Stats, service.Manifests, service.Placement, service.Vault,
		service.Auth, service.Primitives, service.Database, service.Storage, service.Builder, service.Worker,
		service.Gateway, service.Proxy, service.DNS, service.PLM,
	}
	var named []string
	for _, d := range described(shipped()) {
		named = append(named, d.Name)
	}
	require.ElementsMatch(t, core, named)
}
