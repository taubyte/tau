package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
	"github.com/taubyte/tau/services/secrets"
)

// history is a vault holding each name's versions, oldest first, and counting
// its reads.
type history struct {
	held map[string][][]byte
	gets int
	fail error
	prev error
}

func (h *history) Get(_ context.Context, name string) ([]byte, error) {
	h.gets++
	if h.fail != nil {
		return nil, h.fail
	}
	vs := h.held[name]
	if len(vs) == 0 {
		return nil, secrets.ErrNotSet
	}
	return vs[len(vs)-1], nil
}

func (h *history) Previous(_ context.Context, name string) ([]byte, time.Time, error) {
	if h.prev != nil {
		return nil, time.Time{}, h.prev
	}
	vs := h.held[name]
	if len(vs) < 2 {
		return nil, time.Time{}, secrets.ErrNotSet
	}
	return vs[len(vs)-2], time.Time{}, nil
}

func (h *history) set(name string, v []byte) { h.held[name] = append(h.held[name], v) }

func newHistory(t *testing.T) *history {
	t.Helper()
	keys, err := NewKeys()
	require.NoError(t, err)
	h := &history{held: map[string][][]byte{}}
	for name, v := range keys {
		h.set(name, v)
	}
	return h
}

// readAgo makes r's last read of the vault d ago.
func readAgo[T any](r *rotating[T], d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.read = time.Now().Add(-d)
}

func aged[T any](r *rotating[T]) { readAgo(r, reread) }

// No key is minted: a vault without the cloud's keys signs, hashes and seals
// nothing.
func TestACloudKeyIsReadNeverMinted(t *testing.T) {
	ctx := t.Context()
	k := newKeyring(&history{held: map[string][][]byte{}}, "tau:test")
	_, err := k.Signer(ctx)
	require.ErrorIs(t, err, secrets.ErrNotSet)
	_, _, err = k.Pepper(ctx)
	require.ErrorIs(t, err, secrets.ErrNotSet)
	_, err = k.seal(ctx, sealSession, &authv2.SessionRow{Id: "s"})
	require.ErrorIs(t, err, secrets.ErrNotSet)
}

// The newest version is taken up a reread after the last read, and the one it
// replaced is still found by its id.
func TestANewVersionIsTakenUpAfterAReread(t *testing.T) {
	ctx := t.Context()
	h := newHistory(t)
	k := newKeyring(h, "tau:test")
	first, err := k.Signer(ctx)
	require.NoError(t, err)

	keys, err := NewKeys()
	require.NoError(t, err)
	h.set(SigningSecret, keys[SigningSecret])
	again, err := k.Signer(ctx)
	require.NoError(t, err)
	require.Equal(t, first.KeyID(), again.KeyID(), "read again before its reread")

	aged(k.signing)
	second, err := k.Signer(ctx)
	require.NoError(t, err)
	require.NotEqual(t, first.KeyID(), second.KeyID())
	pub, err := k.PublicKey(ctx, first.KeyID())
	require.NoError(t, err)
	require.Equal(t, first.Public(), pub)
}

// An id the node does not hold reads the vault again, but at most once per
// missed: an id anyone may send does not make every request a vault read.
func TestAnUnknownIDReadsTheVaultAtMostOncePerMissed(t *testing.T) {
	ctx := t.Context()
	h := newHistory(t)
	k := newKeyring(h, "tau:test")
	_, err := k.Signer(ctx)
	require.NoError(t, err)
	gets := h.gets

	_, err = k.PublicKey(ctx, "no such kid")
	require.ErrorIs(t, err, errUnknownKey)
	_, err = k.PublicKey(ctx, "nor this one")
	require.ErrorIs(t, err, errUnknownKey)
	require.Equal(t, gets, h.gets, "an unknown id read the vault within missed of the last read")

	readAgo(k.signing, missed)
	_, err = k.PublicKey(ctx, "no such kid")
	require.ErrorIs(t, err, errUnknownKey)
	require.Equal(t, gets+1, h.gets)

	// A version written since is found by that read.
	keys, err := NewKeys()
	require.NoError(t, err)
	h.set(SigningSecret, keys[SigningSecret])
	_, kid, err := signing{"tau:test"}.parse(keys[SigningSecret])
	require.NoError(t, err)
	readAgo(k.signing, missed)
	_, err = k.PublicKey(ctx, kid)
	require.NoError(t, err)
}

// A vault that stops answering leaves the version held in use, and an unknown
// id is then the vault's error.
func TestAKeyHeldOutlivesAnUnansweringVault(t *testing.T) {
	ctx := t.Context()
	h := newHistory(t)
	k := newKeyring(h, "tau:test")
	held, err := k.Signer(ctx)
	require.NoError(t, err)

	h.fail = errors.New("no member answers")
	aged(k.signing)
	still, err := k.Signer(ctx)
	require.NoError(t, err)
	require.Equal(t, held.KeyID(), still.KeyID())
	aged(k.signing)
	_, err = k.PublicKey(ctx, "unknown")
	require.ErrorIs(t, err, h.fail)
}

// A previous version the vault cannot read fails the read, so the node keeps
// what it held rather than forgetting the version before.
func TestAnUnreadablePreviousVersionFailsTheRead(t *testing.T) {
	h := newHistory(t)
	h.prev = errors.New("partials time out")
	_, err := newKeyring(h, "tau:test").Signer(t.Context())
	require.ErrorIs(t, err, h.prev)
	require.ErrorContains(t, err, "previous "+SigningSecret)
}

// A version the same as the one it replaced is held once.
func TestARewrittenVersionIsHeldOnce(t *testing.T) {
	h := newHistory(t)
	h.set(PepperSecret, h.held[PepperSecret][0])
	k := newKeyring(h, "tau:test")
	_, _, err := k.Pepper(t.Context())
	require.NoError(t, err)
	require.Len(t, k.pepper.versions, 1)
}

// A value that is not the key it is named as is refused, naming the secret.
func TestAKeyOfTheWrongShapeIsRefused(t *testing.T) {
	ctx := t.Context()
	for name, use := range map[string]func(*keyring) error{
		SigningSecret: func(k *keyring) error { _, err := k.Signer(ctx); return err },
		PepperSecret:  func(k *keyring) error { _, _, err := k.Pepper(ctx); return err },
		SealingSecret: func(k *keyring) error {
			_, err := k.seal(ctx, sealSession, &authv2.SessionRow{Id: "s"})
			return err
		},
	} {
		h := newHistory(t)
		h.set(name, []byte("short"))
		require.ErrorContains(t, use(newKeyring(h, "tau:test")), name)
	}
}

// An operator's secret is read once and kept.
func TestAnOperatorSecretIsReadOnce(t *testing.T) {
	ctx := t.Context()
	h := newHistory(t)
	h.set("oauth-example.com", []byte("s3cret"))
	k := newKeyring(h, "tau:test")
	for range 2 {
		v, err := k.Secret(ctx, "oauth-example.com")
		require.NoError(t, err)
		require.Equal(t, "s3cret", string(v))
	}
	require.Equal(t, 1, h.gets)
	_, err := k.Secret(ctx, "oauth-elsewhere")
	require.ErrorIs(t, err, secrets.ErrNotSet)
}

// The cloud's signing key changes: tokens signed before verify on every node
// until a second change, and every node signs with the newest.
func TestTheSigningKeyChanges(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	before := f.adminToken()
	p := f.peer()

	change := func() {
		keys, err := NewKeys()
		require.NoError(t, err)
		require.NoError(t, f.vault.Set(ctx, SigningSecret, keys[SigningSecret]))
		aged(f.s.keys.signing)
		aged(p.keys.signing)
	}
	change()
	after := f.adminToken()
	mine, err := f.s.keys.Signer(ctx)
	require.NoError(t, err)
	theirs, err := p.keys.Signer(ctx)
	require.NoError(t, err)
	require.Equal(t, mine.KeyID(), theirs.KeyID(), "two nodes sign with different keys")
	for _, tok := range []string{before, after} {
		_, err := (&sessionHandler{p}).Whoami(ctx, req(&authv2.WhoamiRequest{}, tok))
		require.NoError(t, err)
	}

	change()
	_, err = f.sessions().Whoami(ctx, req(&authv2.WhoamiRequest{}, before))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = f.sessions().Whoami(ctx, req(&authv2.WhoamiRequest{}, after))
	require.NoError(t, err)
}

// The cloud's pepper changes: a password hashed before still signs in, and one
// hashed two changes ago must be set again.
func TestThePepperChanges(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	f.local("dev", authv2.Role_ROLE_MEMBER, authv2.Capability_CAPABILITY_LOGIN)
	login := func() error {
		_, err := f.sessions().Login(ctx, req(&authv2.LoginRequest{Name: "dev", Password: "dev password"}, ""))
		return err
	}
	change := func() {
		keys, err := NewKeys()
		require.NoError(t, err)
		require.NoError(t, f.vault.Set(ctx, PepperSecret, keys[PepperSecret]))
		aged(f.s.keys.pepper)
	}
	change()
	require.NoError(t, login())
	change()
	require.Equal(t, connect.CodeFailedPrecondition, code(t, login()))
}
