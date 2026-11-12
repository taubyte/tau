package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
// The vault is read again a reread after the last read, to take up a new
// version, and for an id the node does not hold once the last read is missed
// old: an id anyone may send must not make every request a vault read.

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
	// SigningSecret is the key access tokens are signed with: an ed25519 seed.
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
	pepper, sealing := make([]byte, PepperSize), make([]byte, SealingSize)
	rand.Read(pepper)
	rand.Read(sealing)
	return map[string][]byte{SigningSecret: signer.Seed(), PepperSecret: pepper, SealingSecret: sealing}, nil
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

const (
	reread = time.Minute
	missed = 5 * time.Second
)

// errUnknownKey is an id no version of a cloud key the vault holds has.
var errUnknownKey = errors.New("auth: the cloud holds no key with that id")

// kind is what one cloud key's raw value becomes, and the id it is named by.
type kind[T any] interface {
	parse(raw []byte) (T, string, error)
}

// rotating is one of the cloud's keys as the vault holds it: the newest version
// and the one it replaced, newest first.
type rotating[T any] struct {
	vault Vault
	name  string
	kind  kind[T]

	mu       sync.Mutex
	versions []version[T]
	read     time.Time
}

type version[T any] struct {
	id  string
	key T
}

func newRotating[T any](v Vault, name string, k kind[T]) *rotating[T] {
	return &rotating[T]{vault: v, name: name, kind: k}
}

// load reads the newest version and the one it replaced. r.mu is held.
func (r *rotating[T]) load(ctx context.Context) error {
	raw, err := r.vault.Get(ctx, r.name)
	if err != nil {
		return fmt.Errorf("auth: reading %s from the secrets service: %w", r.name, err)
	}
	key, id, err := r.kind.parse(raw)
	if err != nil {
		return fmt.Errorf("auth: %s: %w", r.name, err)
	}
	versions := []version[T]{{id, key}}
	prev, _, err := r.vault.Previous(ctx, r.name)
	switch {
	case errors.Is(err, secrets.ErrNotSet):
	case err != nil:
		return fmt.Errorf("auth: reading the previous %s from the secrets service: %w", r.name, err)
	default:
		if key, pid, err := r.kind.parse(prev); err == nil && pid != id {
			versions = append(versions, version[T]{pid, key})
		}
	}
	r.versions, r.read = versions, time.Now()
	return nil
}

// current is the newest version, read again once a reread old. A vault that
// cannot answer then leaves the version held in use.
func (r *rotating[T]) current(ctx context.Context) (string, T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.versions) == 0 || time.Since(r.read) >= reread {
		if err := r.load(ctx); err != nil {
			if len(r.versions) == 0 {
				var zero T
				return "", zero, err
			}
			r.read = time.Now()
		}
	}
	return r.versions[0].id, r.versions[0].key, nil
}

// named is the version id names, read again for an id not held once the last
// read is missed old.
func (r *rotating[T]) named(ctx context.Context, id string) (T, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var zero T
	for range 2 {
		for _, v := range r.versions {
			if v.id == id {
				return v.key, nil
			}
		}
		if len(r.versions) > 0 && time.Since(r.read) < missed {
			break
		}
		if err := r.load(ctx); err != nil {
			return zero, err
		}
	}
	return zero, errUnknownKey
}

// signing is the cloud's token-signing key, named by its kid.
type signing struct{ issuer string }

func (s signing) parse(seed []byte) (*token.Signer, string, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, "", errors.New("not an ed25519 seed")
	}
	signer, err := token.NewSigner(s.issuer, ed25519.NewKeyFromSeed(seed))
	if err != nil {
		return nil, "", err
	}
	return signer, signer.KeyID(), nil
}

// pepper is the cloud's password pepper, named by a digest of it.
type pepper struct{}

func (pepper) parse(raw []byte) ([]byte, string, error) {
	if len(raw) < PepperSize {
		return nil, "", fmt.Errorf("a pepper is at least %d bytes", PepperSize)
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:8]), nil
}

type keyring struct {
	vault   Vault
	signing *rotating[*token.Signer]
	pepper  *rotating[[]byte]
	sealing *rotating[sealingKey]

	mu      sync.Mutex
	secrets map[string][]byte
}

func newKeyring(v Vault, issuer string) *keyring {
	return &keyring{
		vault:   v,
		signing: newRotating[*token.Signer](v, SigningSecret, signing{issuer}),
		pepper:  newRotating[[]byte](v, PepperSecret, pepper{}),
		sealing: newRotating[sealingKey](v, SealingSecret, sealing{}),
		secrets: map[string][]byte{},
	}
}

// Signer is the cloud's newest token signer.
func (k *keyring) Signer(ctx context.Context) (*token.Signer, error) {
	_, s, err := k.signing.current(ctx)
	return s, err
}

// PublicKey is the public half of the cloud's signing key kid names.
func (k *keyring) PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	s, err := k.signing.named(ctx, kid)
	if err != nil {
		return nil, err
	}
	return s.Public(), nil
}

// Pepper is the cloud's newest pepper and its id, for a new hash.
func (k *keyring) Pepper(ctx context.Context) (string, []byte, error) {
	return k.pepper.current(ctx)
}

// PepperNamed is the pepper a stored hash names.
func (k *keyring) PepperNamed(ctx context.Context, id string) ([]byte, error) {
	return k.pepper.named(ctx, id)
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
