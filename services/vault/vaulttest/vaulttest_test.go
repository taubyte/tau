package vaulttest_test

import (
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	keyringv1 "github.com/taubyte/tau/pkg/proto/gen/tau/keyring/v1"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	keyringclient "github.com/taubyte/tau/services/keyring/client"
	"github.com/taubyte/tau/services/keyring/keyringtest"
	"github.com/taubyte/tau/services/vault"
	vaultclient "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/vault/vaulttest"
)

// side is a vault a scenario runs against, and how it gets a secret set.
type side interface {
	hold(t *testing.T, project, environment, name, value string)
}

// real is a vault node, beside the keyring its secrets are sealed by.
type real struct{ c *vaultclient.Client }

func (r real) hold(t *testing.T, project, environment, name, value string) {
	t.Helper()
	require.NoError(t, rpctest.Sent(t, func() error { return r.c.Set(t.Context(), project, environment, name, []byte(value)) }))
}

type mocked struct{ v *vaulttest.Vault }

func (m mocked) hold(t *testing.T, project, environment, name, value string) {
	m.v.Hold(project, environment, name, value)
}

// answer is what a reader was told: a value, or that nothing is set.
type answer struct {
	value  string
	notSet bool
}

func answered(value []byte, err error, notSet error) (answer, error) {
	if errors.Is(err, notSet) {
		return answer{notSet: true}, nil
	}
	return answer{value: string(value)}, err
}

// reads is what a client is told about one secret set and the ones beside it that are
// not, read as a service and as a workload's grant.
func reads(t *testing.T, s side, c *vaultclient.Client) []answer {
	t.Helper()
	ctx := t.Context()
	s.hold(t, "shop", "prod", "stripe", "sk_live_123")
	require.Eventually(t, func() bool {
		got, err := c.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && got == "sk_live_123"
	}, 30*time.Second, 50*time.Millisecond, "the secret set was never read")

	var out []answer
	for _, at := range [][3]string{{"shop", "prod", "stripe"}, {"shop", "dev", "stripe"}, {"shop", "prod", "missing"}} {
		got, err := rpctest.Again(t, func() (string, error) { return c.Secret(ctx, at[0], at[1], at[2]) })
		a, err := answered([]byte(got), err, vaultclient.ErrNotSet)
		require.NoError(t, err)
		out = append(out, a)

		v, err := rpctest.Again(t, func() ([]byte, error) {
			return c.SecretFor(ctx, invoke.Grant{Kind: "secret", Handle: specs.Handle(at[0], at[1], at[2])})
		})
		a, err = answered(v, err, invokesecret.ErrNotSet)
		require.NoError(t, err)
		out = append(out, a)
	}
	return out
}

// kept is what a client keeping secrets is told: the names listed once two are set
// beside one in another environment, and once one of them is deleted.
func kept(t *testing.T, c *vaultclient.Client) [][]string {
	t.Helper()
	ctx := t.Context()
	set := func(environment, name, value string) error {
		return rpctest.Sent(t, func() error { return c.Set(ctx, "shop", environment, name, []byte(value)) })
	}
	unset := func(environment, name string) error {
		return rpctest.Sent(t, func() error { return c.Delete(ctx, "shop", environment, name) })
	}
	require.NoError(t, set("staging", "b", "2"))
	require.NoError(t, set("staging", "a", "1"))
	require.NoError(t, set("dev", "c", "3"))
	var out [][]string
	require.Eventually(t, func() bool {
		names, err := c.List(ctx, "shop", "staging")
		if err != nil || len(names) != 2 {
			return false
		}
		out = append(out, names)
		return true
	}, 30*time.Second, 50*time.Millisecond)
	require.NoError(t, unset("staging", "a"))
	require.NoError(t, unset("staging", "never-set"))
	require.Eventually(t, func() bool {
		names, err := c.List(ctx, "shop", "staging")
		if err != nil || len(names) != 1 {
			return false
		}
		out = append(out, names)
		return true
	}, 30*time.Second, 50*time.Millisecond)
	return out
}

// The mock answers a reader as the vault does, so a test reading through it reads
// what it would read from a vault.
func TestTheMockAnswersAsTheVaultDoes(t *testing.T) {
	mn := peertest.Net(t)
	node := servicetest.New(t, mn)
	node.Start(t, service.CM, cmmock.New(cm.Defaults()).On(node.For(t, service.CM)))
	keyringtest.Serve(t, node)
	v, err := vault.New(node.For(t, vault.Descriptor.Name))
	require.NoError(t, err)
	node.Start(t, vault.Descriptor.Name, v)
	ringed(t, node)

	reader := servicetest.New(t, mn, node)
	c := vaultclient.New(reader.Node)
	t.Cleanup(func() { c.Close() })
	want := reads(t, real{c}, c)
	wantKept := kept(t, c)

	apart := peertest.Net(t)
	m := servicetest.New(t, apart)
	mock := vaulttest.Serve(t, m)
	reader = servicetest.New(t, apart, m)
	servicetest.Finds(t, reader, vaultclient.Protocol, m.ID())
	c = vaultclient.New(reader.Node)
	t.Cleanup(func() { c.Close() })
	require.Equal(t, want, reads(t, mocked{mock}, c))
	require.Positive(t, mock.Asked())
	require.Equal(t, wantKept, kept(t, c))
	require.Equal(t, "2", mock.Held()["shop/staging/b"])

	mock.Fail(connect.NewError(connect.CodePermissionDenied, errors.New("no")))
	_, err = rpctest.Again(t, func() ([]string, error) { return c.List(t.Context(), "shop", "staging") })
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	mock.Fail(errors.New("down"))
	require.Error(t, c.Set(t.Context(), "shop", "staging", "x", nil))
	require.Error(t, c.Delete(t.Context(), "shop", "staging", "b"))
}

// ringed waits until the keyring on node has a ring to seal under.
func ringed(t *testing.T, node *servicetest.Instance) {
	t.Helper()
	peek := keyringclient.New(node)
	t.Cleanup(func() { peek.Close() })
	require.Eventually(t, func() bool {
		for _, id := range peek.Known() {
			api, err := peek.At(id)
			if err != nil {
				continue
			}
			res, err := api.Rings(t.Context(), connect.NewRequest(&keyringv1.Empty{}))
			if err == nil && len(res.Msg.GetRings()) > 0 {
				return true
			}
		}
		return false
	}, 90*time.Second, 50*time.Millisecond, "the keyring never made a ring")
}
