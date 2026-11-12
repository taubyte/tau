package auth

import (
	"context"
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

// at is a clock that stands at one time.
type at time.Time

func (a at) Now() time.Time { return time.Time(a) }

// No key is minted: a vault without the cloud's keys signs, hashes and seals
// nothing.
func TestACloudKeyIsReadNeverMinted(t *testing.T) {
	ctx := t.Context()
	k := newKeyring(&history{held: map[string][][]byte{}}, "tau:test", at{})
	_, err := k.Signer(ctx)
	require.ErrorIs(t, err, secrets.ErrNotSet)
	_, _, err = k.Pepper(ctx)
	require.ErrorIs(t, err, secrets.ErrNotSet)
	_, err = k.seal(ctx, sealSession, &authv2.SessionRow{Id: "s"})
	require.ErrorIs(t, err, secrets.ErrNotSet)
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
		require.ErrorContains(t, use(newKeyring(h, "tau:test", at{})), name)
	}
}

// An operator's secret is read once and kept.
func TestAnOperatorSecretIsReadOnce(t *testing.T) {
	ctx := t.Context()
	h := newHistory(t)
	h.set("oauth-example.com", []byte("s3cret"))
	k := newKeyring(h, "tau:test", at{})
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
		f.now = f.now.Add(secrets.Reread)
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
		f.now = f.now.Add(secrets.Reread)
	}
	change()
	require.NoError(t, login())
	change()
	require.Equal(t, connect.CodeFailedPrecondition, code(t, login()))
}
