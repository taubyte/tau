package auth

import (
	"bytes"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	authv2 "github.com/taubyte/tau/pkg/proto/gen/tau/auth/v2"
)

func (f *fx) gitTokens() gitTokenHandler     { return gitTokenHandler{f.s} }
func (f *fx) forgeTokens() forgeTokenHandler { return forgeTokenHandler{f.s} }

func publicKey(b byte) []byte { return bytes.Repeat([]byte{b}, passkeyKeySize) }

func (f *fx) passkeyKey(token, name string, b byte) *authv2.PasskeyKey {
	f.t.Helper()
	k, err := f.gitTokens().AddPasskeyKey(f.t.Context(), req(&authv2.AddPasskeyKeyRequest{Name: name, PublicKey: publicKey(b)}, token))
	require.NoError(f.t, err)
	return k.Msg
}

func sealedTo(text string, keys ...*authv2.PasskeyKey) []*authv2.SealedToken {
	var out []*authv2.SealedToken
	for _, k := range keys {
		out = append(out, &authv2.SealedToken{Key: k.GetId(), Ciphertext: []byte(text + " for " + k.GetName())})
	}
	return out
}

// A user keeps a key per passkey, and a token per git host encrypted to them,
// which they alone read back; storing one again replaces it.
func TestAUserKeepsTheirGitTokensEncryptedToTheirPasskeys(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, ada := f.account("ada")
	laptop := f.passkeyKey(ada, "laptop", 1)
	phone := f.passkeyKey(ada, "phone", 2)
	require.Equal(t, publicKey(1), laptop.GetPublicKey())
	require.NotZero(t, laptop.GetAddedUnix())

	keys, err := f.gitTokens().ListPasskeyKeys(ctx, req(&authv2.ListPasskeyKeysRequest{}, ada))
	require.NoError(t, err)
	require.Equal(t, []string{"laptop", "phone"}, []string{keys.Msg.GetKeys()[0].GetName(), keys.Msg.GetKeys()[1].GetName()})

	stored, err := f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: "GitHub.com", Sealed: sealedTo("t1", laptop, phone)}, ada))
	require.NoError(t, err)
	require.Equal(t, "github.com", stored.Msg.GetHost())
	got, err := f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, ada))
	require.NoError(t, err)
	require.Len(t, got.Msg.GetSealed(), 2)
	require.NotZero(t, got.Msg.GetStoredUnix())

	_, err = f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: "github.com", Sealed: sealedTo("t2", phone)}, ada))
	require.NoError(t, err)
	got, err = f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, ada))
	require.NoError(t, err)
	require.Equal(t, sealedTo("t2", phone)[0].GetCiphertext(), got.Msg.GetSealed()[0].GetCiphertext(), "connecting a host again replaces its token")
	require.Len(t, got.Msg.GetSealed(), 1)

	_, err = f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: "gitlab.example.com:8443", Sealed: sealedTo("t3", laptop)}, ada))
	require.NoError(t, err)
	hosts, err := f.gitTokens().ListGitTokens(ctx, req(&authv2.ListGitTokensRequest{}, ada))
	require.NoError(t, err)
	require.Len(t, hosts.Msg.GetTokens(), 2)
	require.Equal(t, "github.com", hosts.Msg.GetTokens()[0].GetHost())
	require.Empty(t, hosts.Msg.GetTokens()[0].GetSealed(), "listing names the hosts, without the ciphertexts")

	// Nobody else reads them.
	_, bob := f.account("bob")
	_, err = f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, bob))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: "github.com", Sealed: sealedTo("x", laptop)}, bob))
	require.Equal(t, connect.CodeFailedPrecondition, code(t, err), "a key of somebody else's is not the caller's")
	require.Equal(t, connect.CodeNotFound, code(t, f.removeKey(bob, laptop.GetId())))

	// A key removed takes what was encrypted to it.
	require.NoError(t, f.removeKey(ada, laptop.GetId()))
	_, err = f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "gitlab.example.com:8443"}, ada))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	got, err = f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, ada))
	require.NoError(t, err)
	require.Len(t, got.Msg.GetSealed(), 1)
	require.Equal(t, connect.CodeNotFound, code(t, f.removeKey(ada, laptop.GetId())))
}

func (f *fx) removeKey(token, id string) error {
	_, err := f.gitTokens().RemovePasskeyKey(f.t.Context(), req(&authv2.PasskeyKeyRequest{Id: id}, token))
	return err
}

func TestWhatAPasskeyKeyAndAGitTokenMayBe(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	_, ada := f.account("ada")
	add := func(name string, public []byte) error {
		_, err := f.gitTokens().AddPasskeyKey(ctx, req(&authv2.AddPasskeyKeyRequest{Name: name, PublicKey: public}, ada))
		return err
	}
	require.Equal(t, connect.CodeInvalidArgument, code(t, add("", publicKey(1))))
	require.Equal(t, connect.CodeInvalidArgument, code(t, add(strings.Repeat("k", maxKeyName+1), publicKey(1))))
	require.Equal(t, connect.CodeInvalidArgument, code(t, add("tab\there", publicKey(1))))
	require.Equal(t, connect.CodeInvalidArgument, code(t, add("short", []byte{1, 2, 3})))
	k := f.passkeyKey(ada, "laptop", 1)
	require.Equal(t, connect.CodeAlreadyExists, code(t, add("laptop", publicKey(2))))
	for i := 1; i < maxPasskeyKeys; i++ {
		require.NoError(t, add("k"+strings.Repeat("x", i), publicKey(byte(i))))
	}
	require.Equal(t, connect.CodeFailedPrecondition, code(t, add("one-too-many", publicKey(9))))

	store := func(host string, sealed ...*authv2.SealedToken) error {
		_, err := f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: host, Sealed: sealed}, ada))
		return err
	}
	for _, host := range []string{"", "https://github.com", "git hub.com", "-x.com", strings.Repeat("a", maxHost+1)} {
		require.Equal(t, connect.CodeInvalidArgument, code(t, store(host, sealedTo("t", k)...)), host)
	}
	require.Equal(t, connect.CodeInvalidArgument, code(t, store("github.com")), "encrypted to no key")
	twice := sealedTo("t", k)
	require.Equal(t, connect.CodeInvalidArgument, code(t, store("github.com", twice[0], twice[0])))
	require.Equal(t, connect.CodeInvalidArgument, code(t, store("github.com", &authv2.SealedToken{Key: k.GetId()})))
	require.Equal(t, connect.CodeInvalidArgument, code(t, store("github.com", &authv2.SealedToken{Key: k.GetId(), Ciphertext: make([]byte, maxSealedToken+1)})))
	require.Equal(t, connect.CodeFailedPrecondition, code(t, store("github.com", &authv2.SealedToken{Key: "nope", Ciphertext: []byte("x")})))

	_, err := f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, ada))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "::"}, ada))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
}

func TestEveryGitTokenCallNeedsASignIn(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	h := f.gitTokens()
	_, err := h.AddPasskeyKey(ctx, req(&authv2.AddPasskeyKeyRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = h.ListPasskeyKeys(ctx, req(&authv2.ListPasskeyKeysRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = h.RemovePasskeyKey(ctx, req(&authv2.PasskeyKeyRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = h.StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = h.GetGitToken(ctx, req(&authv2.GitTokenRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
	_, err = h.ListGitTokens(ctx, req(&authv2.ListGitTokensRequest{}, ""))
	require.Equal(t, connect.CodeUnauthenticated, code(t, err))
}

// Before anything is written, a user holds no key and no token.
func TestNothingIsHeldBeforeTheFirstWrite(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	ks, err := f.s.passkeyKeys(ctx, "u")
	require.NoError(t, err)
	require.Empty(t, ks)
	ts, err := f.s.gitTokens(ctx, "u")
	require.NoError(t, err)
	require.Empty(t, ts)
	_, err = f.s.gitToken(ctx, "u", "github.com")
	require.Equal(t, connect.CodeNotFound, code(t, err))
	require.Equal(t, connect.CodeNotFound, code(t, f.s.removePasskeyKey(ctx, "u", "k")))
}

// forge reads an account's keys before it encrypts the token it redeemed, and
// stores what it encrypted; the user reads it back with their passkey.
func TestForgeStoresATokenEncryptedToTheAccountsKeys(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	u, ada := f.account("ada")
	k := f.passkeyKey(ada, "laptop", 1)

	keys, err := f.forgeTokens().PasskeyKeys(ctx, connect.NewRequest(&authv2.AccountKeysRequest{User: u.GetId()}))
	require.NoError(t, err)
	require.Equal(t, publicKey(1), keys.Msg.GetKeys()[0].GetPublicKey())

	_, err = f.forgeTokens().StoreGitToken(ctx, connect.NewRequest(&authv2.StoreAccountTokenRequest{User: u.GetId(), Host: "github.com", Sealed: sealedTo("oauth", k)}))
	require.NoError(t, err)
	got, err := f.gitTokens().GetGitToken(ctx, req(&authv2.GitTokenRequest{Host: "github.com"}, ada))
	require.NoError(t, err)
	require.Equal(t, sealedTo("oauth", k)[0].GetCiphertext(), got.Msg.GetSealed()[0].GetCiphertext())

	_, err = f.forgeTokens().PasskeyKeys(ctx, connect.NewRequest(&authv2.AccountKeysRequest{User: "nobody"}))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.forgeTokens().StoreGitToken(ctx, connect.NewRequest(&authv2.StoreAccountTokenRequest{User: "nobody", Host: "github.com", Sealed: sealedTo("x", k)}))
	require.Equal(t, connect.CodeNotFound, code(t, err))
	_, err = f.forgeTokens().StoreGitToken(ctx, connect.NewRequest(&authv2.StoreAccountTokenRequest{User: u.GetId(), Host: "github.com"}))
	require.Equal(t, connect.CodeInvalidArgument, code(t, err))
}

// A user deleted takes their keys and tokens with them.
func TestDeletingAUserDeletesTheirKeysAndTokens(t *testing.T) {
	f := newFx(t)
	ctx := t.Context()
	u, ada := f.account("ada")
	k := f.passkeyKey(ada, "laptop", 1)
	_, err := f.gitTokens().StoreGitToken(ctx, req(&authv2.StoreGitTokenRequest{Host: "github.com", Sealed: sealedTo("t", k)}, ada))
	require.NoError(t, err)

	_, err = f.users().DeleteUser(ctx, req(&authv2.UserRequest{Id: u.GetId()}, f.adminToken()))
	require.NoError(t, err)
	ks, err := f.s.passkeyKeys(ctx, u.GetId())
	require.NoError(t, err)
	require.Empty(t, ks)
	ts, err := f.s.gitTokens(ctx, u.GetId())
	require.NoError(t, err)
	require.Empty(t, ts)
}
