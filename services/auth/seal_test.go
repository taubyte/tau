package auth

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/taubyte/tau/p2p/rpc/rpctest"
	authv1 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v1"
)

// sealer is the sealing key k seals with now.
func sealer(t *testing.T, k *cloudKeys) sealingKey {
	t.Helper()
	key, err := rpctest.Again(t, func() (sealingKey, error) {
		_, key, err := k.sealing.Current(t.Context())
		return key, err
	})
	require.NoError(t, err)
	return key
}

func sealedSession(t *testing.T, k *cloudKeys, id string) string {
	t.Helper()
	sealed, err := rpctest.Again(t, func() (string, error) {
		return k.seal(t.Context(), sealSession, &authv1.SessionRow{Id: id, User: "u1", Expires: 2})
	})
	require.NoError(t, err)
	return sealed
}

func opensAs(t *testing.T, k *cloudKeys, sealed, id string) {
	t.Helper()
	var got authv1.SessionRow
	require.NoError(t, rpctest.Sent(t, func() error { return k.open(t.Context(), sealSession, sealed, &got) }))
	require.Equal(t, id, got.GetId())
}

// One key seals for the whole cloud, minted by the first node needing it: any node
// opens what another sealed.
func TestOneKeySealsForTheWholeCloud(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	sealed := sealedSession(t, f.s.keys, "s1")
	again := sealedSession(t, f.s.keys, "s1")
	require.NotEqual(t, sealed, again, "two seals of one value look the same")

	p := f.peer()
	opensAs(t, p.keys, sealed, "s1")
	opensAs(t, f.s.keys, sealedSession(t, p.keys, "s2"), "s2")
	require.Equal(t, sealer(t, f.s.keys).kid, sealer(t, p.keys).kid)

	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	require.NoError(t, err)
	altered := append([]byte{}, raw...)
	altered[len(altered)-1] ^= 1
	unknown := append([]byte{}, raw...)
	unknown[0] ^= 1
	for name, bad := range map[string]string{
		"altered":     base64.RawURLEncoding.EncodeToString(altered),
		"unknown kid": base64.RawURLEncoding.EncodeToString(unknown),
		"not base64":  "!!",
		"too short":   base64.RawURLEncoding.EncodeToString(raw[:kidSize]),
	} {
		var got authv1.SessionRow
		require.ErrorIs(t, f.s.keys.open(ctx, sealSession, bad, &got), errSealed, name)
	}
	var pending authv1.PendingRow
	require.ErrorIs(t, f.s.keys.open(ctx, sealPending, sealed, &pending), errSealed, "a session opened as a sign-in")
	var garbled authv1.SessionRow
	key := sealer(t, f.s.keys)
	nonce := make([]byte, 24)
	out := append(append(append([]byte{}, key.kid...), nonce...), key.aead.Seal(nil, nonce, []byte{0xff}, sealAAD(sealSession, key.kid))...)
	require.ErrorIs(t, f.s.keys.open(ctx, sealSession, base64.RawURLEncoding.EncodeToString(out), &garbled), errSealed, "a sealed value that is not the record")
}

// A newer version of the key, minted later by any node, takes over: a node starting
// after it seals with it, a node meeting a value it sealed takes it up, and what the
// older version sealed still opens everywhere.
func TestANewerSealingKeyTakesOver(t *testing.T) {
	f := newFx(t)
	old := sealedSession(t, f.s.keys, "before")
	oldKid := sealer(t, f.s.keys).kid
	mintLater(t, f, SealingSecret, sealing{})
	require.Equal(t, oldKid, sealer(t, f.s.keys).kid, "a node read its keys again before it was due to")

	p := f.peer()
	fresh := sealedSession(t, p.keys, "after")
	require.NotEqual(t, oldKid, sealer(t, p.keys).kid, "a node starting later sealed with the older key")
	opensAs(t, f.s.keys, fresh, "after")
	require.Equal(t, sealer(t, p.keys).kid, sealer(t, f.s.keys).kid, "a node that met the newer key went on sealing with the older")
	opensAs(t, f.s.keys, old, "before")
	opensAs(t, p.keys, old, "before")
}
