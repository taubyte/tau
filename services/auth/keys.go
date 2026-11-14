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

	"github.com/taubyte/tau/core/service"
	"github.com/taubyte/tau/pkg/genesis"
	"github.com/taubyte/tau/pkg/secrets"
	"github.com/taubyte/tau/services/auth/token"
)

// keys.go is auth's key material and an operator's secrets, kept sealed in auth's
// own store (SecretsDatabase) under keys the keyring holds: the cloud's
// token-signing key, its password pepper and its sealing key (seal.go), which the
// first auth node needing one mints; and the admin's password hash and the OAuth and
// OIDC client secrets, which genesis.yaml carries for auth on the boot that finds it.
//
// EVERY KEY IS THE CLOUD'S, never a node's. Each version is a secret of its own
// (secrets.Minted): two nodes minting at once keep both, every node then signs,
// hashes and seals with the same newest, and what any version made is still read by
// the id it carries -- a token's kid, a hash's pepper, a sealed value's kid.

// SecretsDatabase is the replicated database auth keeps its sealed secrets in.
const SecretsDatabase = "auth-secrets"

// The keys auth seals under: one for its own keys and an operator's secrets, one
// for the links' credentials.
const (
	cloudKey = "cloud"
	linksKey = "links"
)

// The cloud's keys, by the names their versions are kept under.
const (
	// SigningSecret is the key access tokens are signed with: an ed25519 key,
	// PKCS#8 PEM.
	SigningSecret = "signing-key"
	// PepperSecret is mixed into every password hash: PepperSize bytes.
	PepperSecret = "pepper"
	// SealingSecret is the key sign-in state is sealed under (seal.go):
	// SealingSize bytes.
	SealingSecret = "sealing-key"
)

const (
	PepperSize  = 32
	SealingSize = 32
)

// AdminSecret is the name genesis.yaml gives the built-in admin's password hash
// (HashAdminPassword) under auth.
const AdminSecret = "admin-password"

// Secret names. A host or provider name never holds a "/".
const (
	secretOAuth = "oauth-"
	secretOIDC  = "oidc-"
)

// OAuthSecretName is the name genesis.yaml gives a forge OAuth app's client secret
// under auth.
func OAuthSecretName(host string) string { return secretOAuth + host }

// OIDCSecretName is the same for an OIDC provider.
func OIDCSecretName(provider string) string { return secretOIDC + provider }

// signing is the cloud's token-signing key, named by its kid.
type signing struct{ issuer string }

func (signing) Mint() ([]byte, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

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

func (pepper) Mint() ([]byte, error) { return random(PepperSize) }

func (pepper) Parse(raw []byte) ([]byte, string, error) {
	if len(raw) < PepperSize {
		return nil, "", fmt.Errorf("a pepper is at least %d bytes", PepperSize)
	}
	sum := sha256.Sum256(raw)
	return slices.Clone(raw), hex.EncodeToString(sum[:8]), nil
}

func random(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// cloudKeys is the cloud's keys and an operator's secrets as auth reads them.
type cloudKeys struct {
	secrets *secrets.Secrets
	signing *secrets.Minted[*token.Signer]
	pepper  *secrets.Minted[[]byte]
	sealing *secrets.Minted[sealingKey]

	mu   sync.Mutex
	held map[string][]byte
}

func newCloudKeys(s *secrets.Secrets, issuer string) *cloudKeys {
	return &cloudKeys{
		secrets: s,
		signing: secrets.NewMinted[*token.Signer](s, cloudKey, SigningSecret, signing{issuer}),
		pepper:  secrets.NewMinted[[]byte](s, cloudKey, PepperSecret, pepper{}),
		sealing: secrets.NewMinted[sealingKey](s, cloudKey, SealingSecret, sealing{}),
		held:    map[string][]byte{},
	}
}

// Signer is the cloud's newest token signer.
func (k *cloudKeys) Signer(ctx context.Context) (*token.Signer, error) {
	_, s, err := k.signing.Current(ctx)
	return s, err
}

// PublicKey is the public half of the cloud's signing key kid names.
func (k *cloudKeys) PublicKey(ctx context.Context, kid string) (ed25519.PublicKey, error) {
	s, err := k.signing.Named(ctx, kid)
	if err != nil {
		return nil, err
	}
	return s.Public(), nil
}

// Pepper is the cloud's newest pepper and its id, for a new hash.
func (k *cloudKeys) Pepper(ctx context.Context) (string, []byte, error) {
	return k.pepper.Current(ctx)
}

// PepperNamed is the pepper a stored hash names.
func (k *cloudKeys) PepperNamed(ctx context.Context, id string) ([]byte, error) {
	return k.pepper.Named(ctx, id)
}

// Secret is an operator's secret by name, read once; secrets.ErrNotFound when
// genesis.yaml carried none by that name.
func (k *cloudKeys) Secret(ctx context.Context, name string) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if v, ok := k.held[name]; ok {
		return slices.Clone(v), nil
	}
	v, err := k.secrets.Get(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("auth: reading %s: %w", name, err)
	}
	k.held[name] = v
	return slices.Clone(v), nil
}

// takeGenesis keeps the secrets genesis.yaml carries for auth, on the boot that finds
// one, waiting by the node's retry for a keyring to seal them under: the file is
// removed once the node's services have started, so what is not kept now is lost.
func (s *Service) takeGenesis(ctx context.Context, h service.Host) error {
	f, ok := service.Get[*genesis.File](h)
	if !ok {
		return nil
	}
	for name, value := range f.For(Descriptor.Name) {
		err := h.Retry().Do(ctx, func() error { return s.secrets.Set(ctx, cloudKey, name, []byte(value)) })
		if err != nil {
			return fmt.Errorf("auth: keeping %s from genesis.yaml: %w", name, err)
		}
	}
	return nil
}
