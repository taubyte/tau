package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
	"github.com/taubyte/tau/services/auth/token"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// mintLater keeps a version of the key name as if minted an hour from now: newer
// than any a node of the fixture mints, as a later mint by any node is.
func mintLater[T any](t *testing.T, f *fx, name string, kind keyring.Kind[T]) {
	t.Helper()
	raw, err := kind.Mint()
	require.NoError(t, err)
	at := time.Now().Add(time.Hour).UnixNano()
	require.NoError(t, rpctest.Sent(t, func() error {
		return f.s.secrets.Set(t.Context(), cloudKey, fmt.Sprintf("%s/%020d-later", name, at), raw)
	}))
}

// Each of the cloud's keys is minted by the first node that needs it, and every node
// then uses the one kept.
func TestACloudKeyIsMintedOnceForEveryNode(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	pepperOf := func(k *cloudKeys) (string, error) {
		return rpctest.Again(t, func() (string, error) {
			id, _, err := k.Pepper(ctx)
			return id, err
		})
	}
	mine, err := rpctest.Again(t, func() (*token.Signer, error) { return f.s.keys.Signer(ctx) })
	require.NoError(t, err)
	mineID, err := pepperOf(f.s.keys)
	require.NoError(t, err)

	p := f.peer()
	theirs, err := rpctest.Again(t, func() (*token.Signer, error) { return p.keys.Signer(ctx) })
	require.NoError(t, err)
	require.Equal(t, mine.KeyID(), theirs.KeyID(), "a second node minted a signing key of its own")
	theirID, err := pepperOf(p.keys)
	require.NoError(t, err)
	require.Equal(t, mineID, theirID)
	for _, name := range []string{SigningSecret, PepperSecret} {
		kept, err := f.s.secrets.List(ctx, name+"/")
		require.NoError(t, err)
		require.Len(t, kept, 1, name)
	}
}

// A kept version that is not the key it is named as is refused, naming it.
func TestAKeyOfTheWrongShapeIsRefused(t *testing.T) {
	for name, use := range map[string]func(*fx) error{
		SigningSecret: func(f *fx) error { _, err := f.s.keys.Signer(f.t.Context()); return err },
		PepperSecret:  func(f *fx) error { _, _, err := f.s.keys.Pepper(f.t.Context()); return err },
		SealingSecret: func(f *fx) error {
			_, err := f.s.keys.seal(f.t.Context(), sealSession, &authv1.SessionRow{Id: "s"})
			return err
		},
	} {
		f := newFx(t)
		require.NoError(t, rpctest.Sent(t, func() error {
			return f.s.secrets.Set(t.Context(), cloudKey, name+"/00000000000000000001-bad", []byte("short"))
		}))
		require.ErrorContains(t, use(f), name)
	}
}

// An operator's secret is what auth's secrets keep: one deleted is gone.
func TestAnOperatorSecretIsWhatIsKept(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	name := OAuthSecretName(f.forge.host)
	v, err := f.s.keys.Secret(ctx, name)
	require.NoError(t, err)
	require.Equal(t, f.forge.secret, string(v))
	require.NoError(t, f.cloud.Delete(ctx, name))
	_, err = f.s.keys.Secret(ctx, name)
	require.ErrorIs(t, err, keyring.ErrNotFound)
	_, err = f.s.keys.Secret(ctx, "oauth-elsewhere")
	require.ErrorIs(t, err, keyring.ErrNotFound)
}

// A newer signing key, minted later, takes over: a token signed before still
// verifies everywhere, and a node meeting a token signed with the newer key signs
// with it from then on.
func TestANewerSigningKeyTakesOver(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	before := f.adminToken()
	mine, err := f.s.keys.Signer(ctx)
	require.NoError(t, err)
	mintLater(t, f, SigningSecret, signing{})

	p := f.peer()
	resp, err := again(t, (&sessionHandler{p}).Login, req(&authv1.LoginRequest{Name: "root", Password: f.adminP}, ""))
	require.NoError(t, err)
	after := resp.Msg.GetSession().GetAccessToken()
	theirs, err := p.keys.Signer(ctx)
	require.NoError(t, err)
	require.NotEqual(t, mine.KeyID(), theirs.KeyID(), "a node starting later signed with the older key")

	_, err = f.sessions().Whoami(ctx, req(&authv1.WhoamiRequest{}, after))
	require.NoError(t, err)
	now, err := f.s.keys.Signer(ctx)
	require.NoError(t, err)
	require.Equal(t, theirs.KeyID(), now.KeyID(), "a node that met the newer key went on signing with the older")
	_, err = (&sessionHandler{p}).Whoami(ctx, req(&authv1.WhoamiRequest{}, before))
	require.NoError(t, err)
}

// A newer pepper, minted later, takes over new hashes; a password hashed under the
// older still signs in on every node.
func TestANewerPepperLeavesOlderHashesSigningIn(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	f.local("dev", authv1.Role_ROLE_USER, authv1.Capability_CAPABILITY_LOGIN)
	mintLater(t, f, PepperSecret, pepper{})
	p := f.peer()
	// A node joining holds the account once its copy of auth's database caught up.
	require.Eventually(t, func() bool {
		u, err := p.byName(ctx, "dev")
		if err != nil {
			return false
		}
		_, err = p.passwordOf(ctx, u.ID)
		return err == nil
	}, 30*time.Second, 20*time.Millisecond, "the node joining never held the account")
	_, err := again(t, (&sessionHandler{p}).Login, req(&authv1.LoginRequest{Name: "dev", Password: "dev password"}, ""))
	require.NoError(t, err)
	id, _, err := p.keys.Pepper(ctx)
	require.NoError(t, err)
	old, _, err := f.s.keys.Pepper(ctx)
	require.NoError(t, err)
	require.NotEqual(t, old, id, "a node starting later hashes under the older pepper")
}
