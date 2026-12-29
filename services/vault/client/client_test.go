package client_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/core/service/servicetest"
	"github.com/taubyte/tau/p2p/peer/peertest"
	"github.com/taubyte/tau/p2p/rpc"
	"github.com/taubyte/tau/p2p/rpc/rpctest"
	"github.com/taubyte/tau/pkg/invoke"
	invokesecret "github.com/taubyte/tau/pkg/invoke/secret"
	"github.com/taubyte/tau/pkg/specs"
	cm "github.com/taubyte/tau/services/cm/client"
	cmmock "github.com/taubyte/tau/services/cm/mock"
	"github.com/taubyte/tau/services/keyring/keyringtest"
	vault "github.com/taubyte/tau/services/vault/client"
	"github.com/taubyte/tau/services/vault/vaulttest"
)

// names waits until the vault lists exactly want, sorted, in shop's prod.
func names(t *testing.T, c *vault.Client, want ...string) {
	t.Helper()
	require.Eventually(t, func() bool {
		got, err := c.List(t.Context(), "shop", "prod")
		slices.Sort(got)
		return err == nil && slices.Equal(want, got)
	}, 30*time.Second, 50*time.Millisecond, "the vault never listed %v", want)
}

// A client reads a secret through the vault it finds, holds it on a live session,
// and drops it when the resource that read it is done with it.
func TestAClientHoldsWhatItReadsOnALiveSession(t *testing.T) {
	mn := peertest.Net(t)
	at := servicetest.New(t, mn)
	at.Start(t, service.CM, cmmock.New(cm.Defaults()).On(at.For(t, service.CM)))
	keyringtest.Serve(t, at)
	vaulttest.Real(t, at)

	reader := servicetest.New(t, mn, at)
	servicetest.Finds(t, reader, vault.Protocol, at.ID())
	c := vault.New(reader.Node)
	t.Cleanup(func() { c.Close() })
	ctx := t.Context()
	require.Eventually(t, func() bool {
		return c.Set(ctx, "shop", "prod", "stripe", []byte("sk")) == nil
	}, 90*time.Second, 50*time.Millisecond, "the vault never kept a secret")
	require.True(t, c.Dialled(at.ID()))

	require.Eventually(t, func() bool {
		got, err := c.Secret(ctx, "shop", "prod", "stripe")
		return err == nil && got == "sk" && c.Watched() == 1 && c.Sessions() == 1
	}, 30*time.Second, 50*time.Millisecond, "the secret was never held on a live session")

	v, err := c.SecretFor(ctx, invoke.Grant{Kind: "secret", Handle: specs.Handle("shop", "prod", "stripe")})
	require.NoError(t, err)
	require.Equal(t, "sk", string(v))
	_, err = c.SecretFor(ctx, invoke.Grant{Kind: "secret", Handle: specs.Handle("shop", "prod", "missing")})
	require.ErrorIs(t, err, invokesecret.ErrNotSet)
	_, err = c.Secret(ctx, "shop", "prod", "missing")
	require.ErrorIs(t, err, vault.ErrNotSet)
	_, err = c.SecretFor(ctx, invoke.Grant{Kind: "secret", Handle: "shop"})
	require.Error(t, err)

	c.Forget("shop", "prod", "stripe")
	c.Forget("shop", "prod", "missing")
	require.Zero(t, c.Cached())

	require.NoError(t, c.Set(ctx, "shop", "prod", "plaid", []byte("p")))
	names(t, c, "plaid", "stripe")
	require.NoError(t, c.Delete(ctx, "shop", "prod", "plaid"))
	names(t, c, "stripe")
}

// A refusal about the request is the vault's answer; any other failure is a vault
// that could not be reached.
func TestAClientSaysWhatTheVaultRefused(t *testing.T) {
	mn := peertest.Net(t)
	m := servicetest.New(t, mn)
	mock := vaulttest.Serve(t, m)
	reader := servicetest.New(t, mn, m)
	servicetest.Finds(t, reader, vault.Protocol, m.ID())
	c := vault.New(reader.Node)
	t.Cleanup(func() { c.Close() })
	ctx := t.Context()

	mock.Fail(connect.NewError(connect.CodeInvalidArgument, errors.New("no such name")))
	require.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(c.Set(ctx, "shop", "prod", "x", nil)))
	mock.Fail(errors.New("down"))
	require.ErrorIs(t, c.Delete(ctx, "shop", "prod", "x"), vault.ErrUnreachable)
	_, err := c.List(ctx, "shop", "prod")
	require.ErrorIs(t, err, vault.ErrUnreachable)
}

// A SECRET WHOSE ANSWER BROKE ON ITS WAY BACK IS READ AGAIN: the vault answered, and
// the one stream its answer came on reset after the answer's headers.
func TestASecretWhoseAnswerBrokeOnItsWayBackIsReadAgain(t *testing.T) {
	mn := peertest.Net(t)
	m := servicetest.New(t, mn)
	mock := vaulttest.Serve(t, m)
	mock.Hold("shop", "prod", "stripe", "sk")
	reader := servicetest.New(t, mn, m)
	servicetest.Finds(t, reader, vault.Protocol, m.ID())
	rpc.SetRetry(reader.Node, rpc.Retry{First: 10 * time.Millisecond, For: 10 * time.Second})
	lossy, answers := rpctest.LoseOn(reader.Node, vault.Protocol)
	c := vault.New(lossy)
	t.Cleanup(func() { c.Close() })
	ctx := t.Context()

	got, err := c.Secret(ctx, "shop", "prod", "stripe")
	require.NoError(t, err)
	require.Equal(t, "sk", got)
	c.Forget("shop", "prod", "stripe")
	// The session's own answer comes on the stream a read's does, so the read is not
	// the one to lose an answer until the session is live.
	require.Eventually(t, func() bool { return c.Sessions() == 1 }, 10*time.Second, 10*time.Millisecond)

	answers.Next()
	got, err = c.Secret(ctx, "shop", "prod", "stripe")
	require.NoError(t, err, "a read whose answer was lost was not asked again")
	require.Equal(t, "sk", got)
	require.Equal(t, 1, answers.Lost())
	require.GreaterOrEqual(t, mock.Asked(), 3, "the read that lost its answer was answered again from the cache")
}

// A client that finds no vault says so rather than answering.
func TestAClientWithNoVaultToFindSaysSo(t *testing.T) {
	alone := servicetest.New(t, peertest.Net(t))
	c := vault.New(alone.Node)
	t.Cleanup(func() { c.Close() })
	require.ErrorIs(t, c.Set(t.Context(), "shop", "prod", "x", nil), vault.ErrUnreachable)
	_, err := c.Secret(t.Context(), "shop", "prod", "x")
	require.ErrorIs(t, err, vault.ErrUnreachable)
}
