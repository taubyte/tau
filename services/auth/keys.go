package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/taubyte/tau/services/auth/token"
	"github.com/taubyte/tau/services/secrets"
)

// keys.go is the key material auth reads from the secrets service: the cloud's
// token-signing key, its password pepper and its sealing key (seal.go), and the
// operator's OAuth client secrets. Auth writes none of it.
//
// EVERY KEY IS THE CLOUD'S, never a node's (D106, D107). Each is generated once
// with the cloud's configuration, sealed into the init bundle and written into
// the vault by `taud init` on every secrets node, so no auth node mints one and
// no two can race to. A key is changed the way the admin password is: a new one
// in the configuration, then a deploy. The vault serves the newest version and
// keeps the one it replaced, and a node holds both: it signs, hashes and seals
// with the newest, and accepts what the one before made. A token names its key
// by kid, a hash its pepper and a sealed value its key by id, so the version
// that made each is found.
//
// Each is read through secrets.Rotating, which says when the vault is read
// again.

// Vault is the part of the secrets client auth uses, already bound to
// VaultService.
type Vault interface {
	Get(ctx context.Context, name string) ([]byte, error)
	// Previous is the version the newest one of name replaced, and when.
	Previous(ctx context.Context, name string) ([]byte, time.Time, error)
}

// VaultService is the cloud scope every auth secret lives in. It is a scope
// no project can name, so no developer's write can land here.
const VaultService = "auth"

// The cloud's keys, by their vault names in VaultService.
const (
	// SigningSecret is the key access tokens are signed with: an ed25519 key,
	// PKCS#8 PEM.
	SigningSecret = "signing-key"
	// PepperSecret is mixed into every password hash: at least PepperSize bytes.
	PepperSecret = "pepper"
	// SealingSecret is the key sign-in state is sealed under (seal.go):
	// SealingSize bytes.
	SealingSecret = "sealing-key"
)

const (
	PepperSize  = 32
	SealingSize = 32
)

// NewKeys is a fresh set of the cloud's keys, by their vault names: what dream
// mints for each cloud, and what spore-drive generates once with a cloud's
// configuration.
func NewKeys() (map[string][]byte, error) {
	_, signer, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		return nil, err
	}
	pepper, sealing := make([]byte, PepperSize), make([]byte, SealingSize)
	rand.Read(pepper)
	rand.Read(sealing)
	return map[string][]byte{
		SigningSecret: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}),
		PepperSecret:  pepper,
		SealingSecret: sealing,
	}, nil
}

// AdminSecret is the vault name of the built-in admin's password hash
// (HashAdminPassword), in the cloud scope VaultService.
const AdminSecret = "admin-password"

// Secret names. A host or provider name never holds a "/", which the vault
// refuses.
const (
	secretOAuth = "oauth-"
	secretOIDC  = "oidc-"
)

// OAuthSecretName is the vault name an operator stores a forge OAuth app's
// client secret under, in the cloud scope VaultService.
func OAuthSecretName(host string) string { return secretOAuth + host }

// OIDCSecretName is the same for an OIDC provider.
func OIDCSecretName(provider string) string { return secretOIDC + provider }

// signing is the cloud's token-signing key, named by its kid.
type signing struct{ issuer string }

func (s signing) Parse(raw []byte) (*token.Signer, string, error) {
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, "", errors.New("not PEM")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, "", err
	}
	key, ok := parsed.(ed25519.PrivateKey)
	if !ok {
		return nil, "", errors.New("not an ed25519 key")
	}
	signer, err := token.NewSigner(s.issuer, key)
	if err != nil {
		return nil, "", err
	}
	return signer, signer.KeyID(), nil
}

// pepper is the cloud's password pepper, named by a digest of it.
type pepper struct{}

func (pepper) Parse(raw []byte) ([]byte, string, error) {
	if len(raw) < PepperSize {
		return nil, "", fmt.Errorf("a pepper is at least %d bytes", PepperSize)
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:8]), nil
}

type keyring struct {
	vault   Vault
	signing *secrets.Rotating[*token.Signer]
	pepper  *secrets.Rotating[[]byte]
	sealing *secrets.Rotating[sealingKey]

	mu      sync.Mutex
	secrets map[string][]byte
}

func newKeyring(v Vault, issuer string, c secrets.Clock) *keyring {
	return &keyring{
		vault:   v,
		signing: secrets.NewRotating[*token.Signer](v, SigningSecret, signing{issuer}, c),
		pepper:  secrets.NewRotating[[]byte](v, PepperSecret, pepper{}, c),
		sealing: secrets.NewRotating[sealingKey](v, SealingSecret, sealing{}, c),
		secrets: map[string][]byte{},
	}
}

// Signer is the cloud's newest token signer.
func (k *keyring) Signer(ctx context.Context) (*token.Signer, error) {
	_, s, err := k.signing.Current(ctx)
	return s, err
}

// PublicKey is the public half of the cloud's signing key kid names.
func (k *keyring) PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	s, err := k.signing.Named(ctx, kid)
	if err != nil {
		return nil, err
	}
	return s.Public(), nil
}

// Pepper is the cloud's newest pepper and its id, for a new hash.
func (k *keyring) Pepper(ctx context.Context) (string, []byte, error) {
	return k.pepper.Current(ctx)
}

// PepperNamed is the pepper a stored hash names.
func (k *keyring) PepperNamed(ctx context.Context, id string) ([]byte, error) {
	return k.pepper.Named(ctx, id)
}

// Secret is an operator's secret by name, read once.
func (k *keyring) Secret(ctx context.Context, name string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if v, ok := k.secrets[name]; ok {
		return slices.Clone(v), nil
	}
	v, err := k.vault.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("auth: reading %s from the secrets service: %w", name, err)
	}
	k.secrets[name] = v
	return slices.Clone(v), nil
}
