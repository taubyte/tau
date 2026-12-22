package auth

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/taubyte/tau/pkg/proto/codec"
	keyring "github.com/taubyte/tau/services/keyring/client"
)

// seal.go is the sign-in state auth hands out instead of keeping (D101): a
// browser sign-in's pending row rides in the OAuth state, a device sign-in's in
// the handle DeviceStart returns, and a session in its refresh token. Signing in,
// polling and refreshing write nothing.
//
// ONE KEY SEALS FOR THE WHOLE CLOUD, SealingSecret, minted by the first auth node
// that needs it like every key of the cloud's (keys.go). A sealed value names its
// key by kid, a digest of it, so what any version sealed still opens after another
// is minted.
//
// A sealed value is base64url(kid | nonce | XChaCha20-Poly1305 ciphertext), its
// purpose and kid authenticated beside it, so a value sealed for one purpose
// never opens as another.

// The purposes a value is sealed for.
const (
	sealPending = "pending"
	sealDevice  = "device"
	sealSession = "session"
)

const kidSize = 8

// errSealed is a sealed value that does not open: not one, altered, sealed for
// another purpose, or under a key the cloud no longer holds.
var errSealed = errors.New("auth: that value is not one auth sealed")

// sealingKey is one version of the cloud's sealing key.
type sealingKey struct {
	kid  []byte
	aead cipher.AEAD
}

// sealing is the cloud's sealing key, named by its kid.
type sealing struct{}

func (sealing) Mint() ([]byte, error) { return random(SealingSize) }

func (sealing) Parse(key []byte) (sealingKey, string, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return sealingKey{}, "", err
	}
	sum := sha256.Sum256(key)
	return sealingKey{kid: sum[:kidSize], aead: aead}, string(sum[:kidSize]), nil
}

func sealAAD(purpose string, kid []byte) []byte {
	return append([]byte(purpose+"\x00"), kid...)
}

// seal is m sealed for purpose under the cloud's key.
func (k *cloudKeys) seal(ctx context.Context, purpose string, m codec.Record) (string, error) {
	_, key, err := k.sealing.Current(ctx)
	if err != nil {
		return "", err
	}
	plain, err := m.MarshalVT()
	if err != nil {
		return "", err
	}
	out := make([]byte, 0, kidSize+chacha20poly1305.NonceSizeX+len(plain)+key.aead.Overhead())
	out = append(out, key.kid...)
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	rand.Read(nonce)
	out = append(out, nonce...)
	out = key.aead.Seal(out, nonce, plain, sealAAD(purpose, key.kid))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// open reads a value sealed for purpose into m, which must be empty. A value that
// does not open is errSealed; a key that cannot be read is another error.
func (k *cloudKeys) open(ctx context.Context, purpose, sealed string, m codec.Record) error {
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil || len(raw) < kidSize+chacha20poly1305.NonceSizeX {
		return errSealed
	}
	kid, nonce, ciphertext := raw[:kidSize], raw[kidSize:kidSize+chacha20poly1305.NonceSizeX], raw[kidSize+chacha20poly1305.NonceSizeX:]
	key, err := k.sealing.Named(ctx, string(kid))
	if errors.Is(err, keyring.ErrNoVersion) {
		return errSealed
	}
	if err != nil {
		return err
	}
	plain, err := key.aead.Open(nil, nonce, ciphertext, sealAAD(purpose, kid))
	if err != nil {
		return errSealed
	}
	if err := codec.Decode(plain, m); err != nil {
		return errSealed
	}
	return nil
}
