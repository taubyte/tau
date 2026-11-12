package auth

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/require"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/services/secrets"
)

// sealer is the sealing key k seals with now.
func sealer(t *testing.T, k *keyring) sealingKey {
	t.Helper()
	_, key, err := k.sealing.Current(t.Context())
	require.NoError(t, err)
	return key
}

func sealedSession(t *testing.T, k *keyring, id string) string {
	t.Helper()
	sealed, err := k.seal(t.Context(), sealSession, &authv2.SessionRow{Id: id, User: "u1", Expires: 2})
	require.NoError(t, err)
	return sealed
}

func opensAs(t *testing.T, k *keyring, sealed, id string) {
	t.Helper()
	var got authv2.SessionRow
	require.NoError(t, k.open(t.Context(), sealSession, sealed, &got))
	require.Equal(t, id, got.GetId())
}

// One key seals for the whole cloud, the one init wrote: any node opens what
// another sealed.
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
		var got authv2.SessionRow
		require.ErrorIs(t, f.s.keys.open(ctx, sealSession, bad, &got), errSealed, name)
	}
	var pending authv2.PendingRow
	require.ErrorIs(t, f.s.keys.open(ctx, sealPending, sealed, &pending), errSealed, "a session opened as a sign-in")
	var garbled authv2.SessionRow
	key := sealer(t, f.s.keys)
	nonce := make([]byte, 24)
	out := append(append(append([]byte{}, key.kid...), nonce...), key.aead.Seal(nil, nonce, []byte{0xff}, sealAAD(sealSession, key.kid))...)
	require.ErrorIs(t, f.s.keys.open(ctx, sealSession, base64.RawURLEncoding.EncodeToString(out), &garbled), errSealed, "a sealed value that is not the record")
}

// A new version of the key, written by a deploy, rotates it: nodes take it up
// once they read the vault again, and what the old one sealed still opens as the
// previous version.
func TestTheSealingKeyRotates(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	old := sealedSession(t, f.s.keys, "before")
	oldKid := sealer(t, f.s.keys).kid

	rotated := make([]byte, 32)
	rotated[0] = 1
	require.NoError(t, f.vault.Set(ctx, SealingSecret, rotated))
	require.Equal(t, oldKid, sealer(t, f.s.keys).kid, "the key was read again before its reread")

	f.now = f.now.Add(secrets.Reread)
	fresh := sealedSession(t, f.s.keys, "after")
	require.NotEqual(t, oldKid, sealer(t, f.s.keys).kid)
	opensAs(t, f.s.keys, old, "before")
	opensAs(t, f.s.keys, fresh, "after")

	// A node that comes later reads both, and one that met the new kid before its
	// reread takes it up.
	p := f.peer()
	opensAs(t, p.keys, old, "before")
	opensAs(t, p.keys, fresh, "after")

	// Rotated twice, the first key is gone.
	require.NoError(t, f.vault.Set(ctx, SealingSecret, make([]byte, 32)))
	f.now = f.now.Add(secrets.Reread)
	sealedSession(t, f.s.keys, "twice")
	var got authv2.SessionRow
	require.ErrorIs(t, f.s.keys.open(ctx, sealSession, old, &got), errSealed)
}
