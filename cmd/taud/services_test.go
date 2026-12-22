package main

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/instance/dream"
	"github.com/taubyte/tau/p2p/peer/peertest"
)

// A dream runs the node taud runs: the same services, in the same order.
func TestADreamShipsWhatTaudShips(t *testing.T) {
	require.Equal(t, shipped{}.Descriptors(), (dream.Shipped{}).Hand().Descriptors())
}

// Each service taud describes is the one it makes by that name on a node's host, and
// nothing else is made.
func TestWhatTaudDescribesIsWhatItMakes(t *testing.T) {
	in := servicetest.New(t, peertest.Net(t))
	for _, d := range (shipped{}).Descriptors() {
		made, err := shipped{}.New(d.Name, in.For(t, d.Name))
		require.NoError(t, err, d.Name)
		t.Cleanup(func() { made.Close() })
		require.Equal(t, d, made.Descriptor())
	}
	_, err := shipped{}.New("registery", in.For(t, "registery"))
	require.ErrorIs(t, err, service.ErrNotShipped)

	refused := errors.New("no section here")
	in.Configure(service.Auth, func(any) error { return refused })
	_, err = shipped{}.New(service.Auth, in.For(t, service.Auth))
	require.ErrorIs(t, err, refused, "a refusal is the service's, with no service beside it")
}

// Every service but plm and forge runs when a file names none: each listens where
// its config says and has no default.
func TestAnUnnamedListRunsEveryServiceButPLMAndForge(t *testing.T) {
	names := running()
	require.Len(t, names, len(shipped{}.Descriptors())-2)
	require.NotContains(t, names, service.PLM)
	require.NotContains(t, names, service.Forge)
	require.Equal(t, service.Keyring, names[0], "the keyring first: the others seal their keys under it")
}

// Every service taud ships names itself with core's name for it, which is what
// everything naming a service uses.
func TestEveryShippedServiceIsNamedByCore(t *testing.T) {
	core := []string{
		service.Keyring, service.CM, service.Manifests, service.Placement, service.Vault,
		service.Auth, service.Primitives, service.Database, service.Storage, service.Registry, service.Builder, service.Worker,
		service.Gateway, service.Proxy, service.DNS, service.PLM, service.Forge, service.Control,
	}
	var named []string
	for _, d := range (shipped{}).Descriptors() {
		named = append(named, d.Name)
	}
	require.ElementsMatch(t, core, named)
}
